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

	gpuconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/util"
)

// Filter checks target ownership, then returns source candidates when a Transformer is present.
func (s *AccompanyResourceStrategy) Filter(
	ctx *allocate.AllocationContext,
	availableDevices []string,
) ([]string, error) {
	valid, errMsg := strategies.IsBindingContextValid(ctx, availableDevices, true)
	if !valid {
		return nil, fmt.Errorf("%s", errMsg)
	}

	// Adapter installs this filter for GPUs, but only qualifying hint requests need it.
	if ctx.Transformer == nil && ctx.DeviceNameToTypeMap[ctx.ResourceName] == gpuconsts.GPUDeviceType {
		return availableDevices, nil
	}

	// Use target IDs locally; leave the source request and allocation context unchanged.
	resourceName := ctx.ResourceName
	devices := availableDevices
	if ctx.Transformer != nil {
		resourceName = ctx.Transformer.GetTransformedResourceName()
		if resourceName == "" {
			return nil, fmt.Errorf("transformed resource name is empty")
		}
		var err error
		devices, err = ctx.Transformer.Transform(ctx, devices)
		if err != nil {
			return nil, err
		}
	}

	filteredDevices, err := s.filterDevices(ctx, resourceName, devices)
	if err != nil {
		return nil, err
	}
	if ctx.Transformer != nil {
		return ctx.Transformer.PostTransform(ctx, availableDevices, filteredDevices)
	}
	return filteredDevices, nil
}

func (s *AccompanyResourceStrategy) filterDevices(
	ctx *allocate.AllocationContext,
	resourceName string,
	availableDevices []string,
) ([]string, error) {
	resourceType := util.ResolveResourceName(ctx.DeviceNameToTypeMap, resourceName, false)
	if resourceType == "" {
		return nil, fmt.Errorf("invalid resource %s in state", resourceName)
	}

	annotationKey := ""
	if ctx.GPUQRMPluginConfig != nil {
		annotationKey = ctx.GPUQRMPluginConfig.AccompanyResourceSharedAnnotationKey
	}
	resourceState := ctx.MachineState[v1.ResourceName(resourceType)]
	free := sets.NewString()

	// Never restore free devices removed by an earlier filter. Reuse is handled by Bind.
	for _, deviceID := range availableDevices {
		if classifyResourceOwnership(resourceState[deviceID], annotationKey) == resourceFree {
			free.Insert(deviceID)
		}
	}

	if !isSharedDeviceAllocationRequested(ctx) {
		return free.List(), nil
	}

	topology, err := ctx.DeviceTopologyRegistry.GetDeviceTopology(resourceName)
	if err != nil {
		return nil, fmt.Errorf("failed to get device topology for resource %s: %w", resourceName, err)
	}

	// Kubelet omits occupied devices from availability, so find shareable owners in state.
	shared := sets.NewString()
	for deviceID, allocationState := range resourceState {
		if classifyResourceOwnership(allocationState, annotationKey) != resourceShared {
			continue
		}
		if healthy, ok := topology.IsDeviceHealthy(deviceID); ok && healthy {
			shared.Insert(deviceID)
		}
	}

	// Prefer existing shared devices before consuming free ones.
	return append(shared.List(), free.List()...), nil
}

type resourceOwnership int

const (
	resourceFree resourceOwnership = iota
	resourceShared
	resourceExclusive
)

// classifyResourceOwnership treats a device as shared only when every owner opted in.
// Any exclusive or unknown owner makes the whole device exclusive.
func classifyResourceOwnership(
	allocationState *state.AllocationState,
	annotationKey string,
) resourceOwnership {
	if allocationState == nil {
		return resourceFree
	}

	hasOwner := false
	for _, containerEntries := range allocationState.PodEntries {
		for _, allocationInfo := range containerEntries {
			hasOwner = true
			if allocationInfo == nil ||
				!util.IsSharedDeviceAllocationRequested(allocationInfo.Annotations, annotationKey) {
				return resourceExclusive
			}
		}
	}
	if !hasOwner {
		return resourceFree
	}
	return resourceShared
}
