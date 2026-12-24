/*
Copyright 2022 The Katalyst Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package accompanyresource

import (
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/util"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

const (
	// metricNameNoAccompanyAffinityDevices is the metric name to record the number of
	// instances when the accompany strategy could not find any affinity devices between
	// the accompany resource and the main resource.
	metricNameNoAccompanyAffinityDevices = "no_accompany_affinity_devices"

	// metricNameMissingAccompanyAffinityDevice reports an allocated accompany device without a target mapping.
	metricNameMissingAccompanyAffinityDevice = "missing_accompany_affinity_device"

	// metricNameNotEnoughAllocatedDevicesAccompanyBind is the metric name to record the number of
	// instances when the accompany strategy could not find enough affinity devices to satisfy
	// the requested allocation.
	metricNameNotEnoughAllocatedDevicesAccompanyBind = "not_enough_allocated_devices_accompany_bind"
)

// Bind selects mapped targets from filtered candidates in every mode; hybrid controls sharing and rounding.
func (s *AccompanyResourceStrategy) Bind(ctx *allocate.AllocationContext, sortedDevices []string) (*allocate.AllocationResult, error) {
	general.InfoS("accompany device strategy binding called",
		"available devices", sortedDevices)

	enableHybridAccompanyResourceAllocation := ctx != nil &&
		ctx.GPUQRMPluginConfig != nil &&
		ctx.GPUQRMPluginConfig.EnableHybridAccompanyResourceAllocation

	requestSharedDeviceAllocation := isSharedDeviceAllocationRequested(ctx)

	// Count reusable devices once; only shared requests may bypass the capacity check.
	bindingCandidates := sortedDevices
	if ctx != nil && ctx.DeviceReq != nil {
		bindingCandidates = sets.NewString(sortedDevices...).Union(
			sets.NewString(ctx.DeviceReq.ReusableDevices...),
		).List()
	}
	valid, errMsg := strategies.IsBindingContextValid(
		ctx,
		bindingCandidates,
		requestSharedDeviceAllocation,
	)
	if !valid {
		return &allocate.AllocationResult{
			Success:      false,
			ErrorMessage: errMsg,
		}, fmt.Errorf("%s", errMsg)
	}

	// Topology uses resource names, while MachineState uses resolved device types.
	accompanyResourceName := ctx.AccompanyResourceName
	if accompanyResourceName == "" {
		return &allocate.AllocationResult{
			Success:      false,
			ErrorMessage: "no accompany resource name specified",
		}, fmt.Errorf("no accompany resource name specified")
	}

	resourceName := ctx.ResourceName

	// Reusable devices count toward the current request.
	allocatedDevices := sets.NewString(ctx.DeviceReq.ReusableDevices...)
	machineState := ctx.MachineState

	accompanyResourceNameInState := util.ResolveResourceName(ctx.DeviceNameToTypeMap, accompanyResourceName, false)
	if accompanyResourceNameInState == "" {
		return &allocate.AllocationResult{
			Success:      false,
			ErrorMessage: fmt.Sprintf("invalid accompany resource %s in state", accompanyResourceName),
		}, fmt.Errorf("invalid accompany resource %s in state", accompanyResourceName)
	}

	accompanyAllocatedDeviceIDs := machineState.GetAllocatedDeviceIDs(v1.ResourceName(accompanyResourceNameInState), ctx.ResourceReq.PodUid, ctx.ResourceReq.ContainerName)
	if len(accompanyAllocatedDeviceIDs) == 0 {
		return &allocate.AllocationResult{
			Success:      false,
			ErrorMessage: fmt.Sprintf("no accompany resource device found for pod %s, container %s, resource %s", ctx.ResourceReq.PodUid, ctx.ResourceReq.ContainerName, accompanyResourceNameInState),
		}, fmt.Errorf("no accompany resource device found for pod %s, container %s, resource %s", ctx.ResourceReq.PodUid, ctx.ResourceReq.ContainerName, accompanyResourceNameInState)
	}

	resourceNameInState := util.ResolveResourceName(ctx.DeviceNameToTypeMap, resourceName, false)
	if resourceNameInState == "" {
		return &allocate.AllocationResult{
			Success:      false,
			ErrorMessage: fmt.Sprintf("invalid resource %s in state", resourceName),
		}, fmt.Errorf("invalid resource %s in state", resourceName)
	}

	// On topology errors, use retained inventory only for fully covered reuse.
	reuseDevicesOnTopologyError := func(topologyErr error) (*allocate.AllocationResult, error) {
		if allocatedDevices.Len() > 0 {
			required, err := machineState.CalculateTargetDevicesToAllocate(
				len(machineState[v1.ResourceName(accompanyResourceNameInState)]),
				len(machineState[v1.ResourceName(resourceNameInState)]),
				len(accompanyAllocatedDeviceIDs),
				enableHybridAccompanyResourceAllocation,
			)
			if err == nil && allocatedDevices.Len() >= required {
				return &allocate.AllocationResult{
					AllocatedDevices: allocatedDevices.UnsortedList(),
					Success:          true,
				}, nil
			}
		}
		return nil, topologyErr
	}

	// Inventory ratios must use live topology instead of retained state entries.
	accompanyTopology, err := ctx.DeviceTopologyRegistry.GetDeviceTopology(accompanyResourceName)
	if err != nil {
		return reuseDevicesOnTopologyError(fmt.Errorf("failed to get device topology for accompany resource %s: %w", accompanyResourceName, err))
	}
	targetTopology, err := ctx.DeviceTopologyRegistry.GetDeviceTopology(resourceName)
	if err != nil {
		return reuseDevicesOnTopologyError(fmt.Errorf("failed to get device topology for resource %s: %w", resourceName, err))
	}
	devicesToAllocate, err := machineState.CalculateTargetDevicesToAllocate(
		len(accompanyTopology.Devices),
		len(targetTopology.Devices),
		len(accompanyAllocatedDeviceIDs),
		enableHybridAccompanyResourceAllocation,
	)
	if err != nil {
		return failedAllocationResult(fmt.Errorf("failed to calculate target devices to allocate: %w", err))
	}

	if allocatedDevices.Len() >= devicesToAllocate {
		return &allocate.AllocationResult{
			AllocatedDevices: allocatedDevices.UnsortedList(),
			Success:          true,
		}, nil
	}

	affinityDevices, err := ctx.DeviceTopologyRegistry.GetAffinityDevices(accompanyResourceName, resourceName)
	if err != nil {
		general.Warningf("failed to get affinity devices between %s and %s: %v", accompanyResourceName, resourceName, err)
		return nil, fmt.Errorf("failed to get affinity devices between %s and %s: %w", accompanyResourceName, resourceName, err)
	}

	priorityDimensions := accompanyTopology.PriorityDimensions

	// If no priority dimensions are specified from accompany device, use NUMA as the default priority dimension.
	if len(priorityDimensions) == 0 {
		priorityDimensions = []string{machine.DimensionNuma}
	}

	general.Infof("Get affinity devices from allocated devices: %v", affinityDevices)

	if len(affinityDevices) == 0 {
		general.Warningf("no affinity devices between accompany resource %s and main resource %s, pod: %s/%s, container: %s",
			accompanyResourceName, ctx.ResourceName,
			ctx.ResourceReq.PodNamespace, ctx.ResourceReq.PodName, ctx.ResourceReq.ContainerName)
		emitAccompanyResourceAllocationMetric(ctx, metricNameNoAccompanyAffinityDevices, accompanyResourceName)

		return &allocate.AllocationResult{
			Success:          true,
			AllocatedDevices: []string{},
		}, nil
	}

	return s.allocateAffinityDevices(
		ctx,
		accompanyAllocatedDeviceIDs,
		affinityDevices,
		priorityDimensions,
		sortedDevices,
		allocatedDevices,
		devicesToAllocate,
		accompanyResourceName,
	)
}

// allocateAffinityDevices binds mapped targets in the filtered candidate order.
func (s *AccompanyResourceStrategy) allocateAffinityDevices(
	ctx *allocate.AllocationContext,
	allocatedAccompanyResourceIDs []string,
	affinityByAccompanyResource map[string]map[string]machine.DeviceIDs,
	priorityDimensions []string,
	sortedDevices []string,
	selected sets.String,
	devicesToAllocate int,
	accompanyResourceName string,
) (*allocate.AllocationResult, error) {
	affinityDeviceIDs := resolveAffinityDeviceIDsForAccompanyResources(
		ctx,
		allocatedAccompanyResourceIDs,
		affinityByAccompanyResource,
		priorityDimensions,
	)

	// Keep the candidate order from filtering and sorting; do not substitute unmapped devices.
	for _, deviceID := range sortedDevices {
		if !affinityDeviceIDs.Has(deviceID) {
			continue
		}
		selected.Insert(deviceID)
		if selected.Len() >= devicesToAllocate {
			return &allocate.AllocationResult{
				AllocatedDevices: selected.List(),
				Success:          true,
			}, nil
		}
	}

	return partialAllocationResult(
		ctx,
		selected.List(),
		devicesToAllocate,
		accompanyResourceName,
	)
}

// resolveAffinityDeviceIDsForAccompanyResources resolves target devices using the configured priority dimensions.
// Missing mappings are logged and reported without discarding valid mappings.
func resolveAffinityDeviceIDsForAccompanyResources(
	ctx *allocate.AllocationContext,
	allocatedAccompanyResourceIDs []string,
	affinityByAccompanyResource map[string]map[string]machine.DeviceIDs,
	priorityDimensions []string,
) sets.String {
	targetDeviceByAccompanyResource := util.ResolveAffinityDeviceByAccompanyResource(
		affinityByAccompanyResource,
		priorityDimensions,
	)
	affinityDeviceIDs := sets.NewString()
	for _, accompanyResourceID := range allocatedAccompanyResourceIDs {
		resourceID, ok := targetDeviceByAccompanyResource[accompanyResourceID]
		if !ok {
			general.Errorf("no affinity device found for accompany resource device %s, pod: %s/%s, container: %s, resourceName: %s, accompanyResource: %s",
				accompanyResourceID, ctx.ResourceReq.PodNamespace, ctx.ResourceReq.PodName,
				ctx.ResourceReq.ContainerName, ctx.ResourceName, ctx.AccompanyResourceName)
			emitAccompanyResourceAllocationMetric(ctx, metricNameMissingAccompanyAffinityDevice, ctx.AccompanyResourceName,
				metrics.MetricTag{Key: "accompanyDeviceID", Val: accompanyResourceID})
			continue
		}
		affinityDeviceIDs.Insert(resourceID)
	}
	return affinityDeviceIDs
}

func failedAllocationResult(err error) (*allocate.AllocationResult, error) {
	return &allocate.AllocationResult{
		Success:      false,
		ErrorMessage: err.Error(),
	}, err
}

// partialAllocationResult intentionally accepts fewer devices than the calculated target.
// The selected devices are the final best-effort allocation, not a pending shortfall.
func partialAllocationResult(
	ctx *allocate.AllocationContext,
	allocatedDevices []string,
	devicesToAllocate int,
	accompanyResourceName string,
) (*allocate.AllocationResult, error) {
	general.Warningf("not enough devices to allocate: need %d, have %d, pod: %s/%s, container: %s, resourceName: %s, accompanyResource: %s",
		devicesToAllocate, len(allocatedDevices),
		ctx.ResourceReq.PodNamespace, ctx.ResourceReq.PodName, ctx.ResourceReq.ContainerName,
		ctx.ResourceName, accompanyResourceName)
	emitAccompanyResourceAllocationMetric(ctx, metricNameNotEnoughAllocatedDevicesAccompanyBind, accompanyResourceName)

	return &allocate.AllocationResult{
		Success:          true,
		AllocatedDevices: allocatedDevices,
	}, nil
}

// emitAccompanyResourceAllocationMetric emits a raw metric tagged with the pod / container /
// resource information that is common across the various accompany allocation failure
// scenarios.
func emitAccompanyResourceAllocationMetric(ctx *allocate.AllocationContext, metricName string, accompanyResourceName string, extraTags ...metrics.MetricTag) {
	tags := metrics.ConvertMapToTags(map[string]string{
		"podNamespace":          ctx.ResourceReq.PodNamespace,
		"podName":               ctx.ResourceReq.PodName,
		"containerName":         ctx.ResourceReq.ContainerName,
		"resourceName":          ctx.ResourceName,
		"accompanyResourceName": accompanyResourceName,
	})
	_ = ctx.Emitter.StoreInt64(metricName, 1, metrics.MetricTypeNameRaw, append(tags, extraTags...)...)
}
