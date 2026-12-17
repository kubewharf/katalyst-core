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
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/allocation"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/canonical"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/noop"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestAccompanyResourceFilter(t *testing.T) {
	t.Parallel()

	const annotationKey = "example.com/shared"
	tests := []struct {
		name       string
		annotation string
		available  []string
		reusable   []string
		expected   []string
	}{
		{
			name:      "exclusive excludes every occupied device",
			available: []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7"},
			expected:  []string{"r0", "r6"},
		},
		{
			name:       "shared first despite free device sorting earlier",
			annotation: " TRUE ",
			available:  []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7"},
			expected:   []string{"r1", "r0", "r6"},
		},
		{
			name:       "shared owner outside available set and NUMA hint",
			annotation: "true",
			expected:   []string{"r1"},
		},
		{
			name:       "does not restore free devices removed by earlier filters",
			annotation: "true",
			available:  []string{"r2"},
			expected:   []string{"r1"},
		},
		{
			name:      "exclusive does not bypass ownership for reusable devices",
			available: []string{"r2"},
			reusable:  []string{"r2"},
			expected:  []string{},
		},
		{
			name:       "shared preserves reusable device without duplicating it",
			annotation: "true",
			available:  []string{"r1", "r1"},
			reusable:   []string{"r1"},
			expected:   []string{"r1"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			topologyRegistry := machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{})
			topologyRegistry.RegisterDeviceTopologyProvider("rdma", machine.NewDeviceTopologyProvider())
			require.NoError(t, topologyRegistry.SetDeviceTopology("rdma", &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"r1": {Health: v1alpha1.Healthy, NumaNodes: []int{1}},
					"r4": {Health: v1alpha1.Unhealthy},
				},
			}))

			ctx := &allocate.AllocationContext{
				ResourceName:          "rdma",
				AccompanyResourceName: "gpu",
				ResourceReq: &v1alpha1.ResourceRequest{
					Annotations: map[string]string{annotationKey: tt.annotation},
				},
				DeviceReq: &v1alpha1.DeviceRequest{
					DeviceRequest:   10,
					ReusableDevices: tt.reusable,
				},
				GPUQRMPluginConfig: &qrm.GPUQRMPluginConfig{
					EnableHybridAccompanyResourceAllocation: true,
					AccompanyResourceSharedAnnotationKey:    annotationKey,
				},
				DeviceTopologyRegistry: topologyRegistry,
				DeviceNameToTypeMap:    map[string]string{"rdma": "rdma"},
				HintNodes:              machine.NewCPUSet(0),
				MachineState: state.AllocationResourcesMap{
					"rdma": {
						"r0": nil,
						"r1": resourceStateWithOwners(annotationKey, "true"),
						"r2": resourceStateWithOwners(annotationKey, "false"),
						"r3": resourceStateWithOwners(annotationKey, "true", "false"),
						"r4": resourceStateWithOwners(annotationKey, "true"),
						"r5": {PodEntries: state.PodEntries{"unknown": {"container": nil}}},
						"r6": {PodEntries: state.PodEntries{}},
						"r7": resourceStateWithOwners(annotationKey, "true"),
					},
				},
			}

			actual, err := NewAccompanyResourceStrategy().Filter(ctx, tt.available)
			require.NoError(t, err)
			require.Equal(t, tt.expected, actual)
		})
	}
}

func TestAccompanyResourceFilterWithoutDeviceMapper(t *testing.T) {
	t.Parallel()

	for _, resourceName := range []string{"gpu", "rdma", "other"} {
		resourceName := resourceName
		t.Run(resourceName, func(t *testing.T) {
			t.Parallel()

			ctx := &allocate.AllocationContext{
				ResourceName:           resourceName,
				ResourceReq:            &v1alpha1.ResourceRequest{},
				DeviceReq:              &v1alpha1.DeviceRequest{},
				DeviceTopologyRegistry: machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{}),
				DeviceNameToTypeMap:    map[string]string{resourceName: "devices"},
				MachineState: state.AllocationResourcesMap{
					"devices": {"d0": resourceStateWithOwners("shared", "false"), "d1": nil},
				},
			}
			devices := []string{"d1", "d0"}
			strategy := NewAccompanyResourceStrategy()
			filtered, err := strategy.Filter(ctx, devices)
			require.NoError(t, err)
			require.Equal(t, []string{"d1"}, filtered)
			require.Equal(t, []string{"d1", "d0"}, devices)

			ctx.AccompanyResourceName = "source"
			filtered, err = strategy.Filter(ctx, devices)
			require.NoError(t, err)
			require.Equal(t, []string{"d1"}, filtered)
		})
	}
}

func TestAccompanyResourceFilterValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ctx  *allocate.AllocationContext
		err  string
	}{
		{name: "nil context", err: "allocation context is nil"},
		{name: "nil device request", ctx: &allocate.AllocationContext{}, err: "device request is nil"},
		{name: "nil resource request", ctx: &allocate.AllocationContext{DeviceReq: &v1alpha1.DeviceRequest{}}, err: "resource request is nil"},
		{name: "nil topology registry", ctx: &allocate.AllocationContext{DeviceReq: &v1alpha1.DeviceRequest{}, ResourceReq: &v1alpha1.ResourceRequest{}}, err: "GPU topology registry is nil"},
		{
			name: "invalid resource mapping",
			ctx: &allocate.AllocationContext{
				DeviceReq: &v1alpha1.DeviceRequest{}, ResourceReq: &v1alpha1.ResourceRequest{},
				DeviceTopologyRegistry: machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{}),
				ResourceName:           "rdma", AccompanyResourceName: "gpu",
			},
			err: "invalid resource rdma in state",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewAccompanyResourceStrategy().Filter(tt.ctx, nil)
			require.ErrorContains(t, err, tt.err)
		})
	}
}

func TestAccompanyResourceFilterAndBind(t *testing.T) {
	t.Parallel()

	const annotationKey = "example.com/shared"
	for _, sharedRequest := range []bool{false, true} {
		sharedRequest := sharedRequest
		for _, sharedOwner := range []bool{false, true} {
			sharedOwner := sharedOwner
			t.Run(fmt.Sprintf("shared-request=%t/shared-owner=%t", sharedRequest, sharedOwner), func(t *testing.T) {
				t.Parallel()
				ctx := &allocate.AllocationContext{
					ResourceName: "rdma", AccompanyResourceName: "gpu",
					ResourceReq: &v1alpha1.ResourceRequest{
						PodUid: "new-pod", ContainerName: "container",
						Annotations: map[string]string{annotationKey: fmt.Sprint(sharedRequest)},
					},
					DeviceReq:              &v1alpha1.DeviceRequest{DeviceName: "rdma", DeviceRequest: 1, AvailableDevices: []string{"r0"}},
					GPUQRMPluginConfig:     qrm.NewGPUQRMPluginConfig(),
					DeviceNameToTypeMap:    map[string]string{"gpu": "gpu", "rdma": "rdma"},
					Emitter:                metrics.DummyMetrics{},
					DeviceTopologyRegistry: buildSingleDimensionAffinityRegistry("pcie", []string{"r0", "r1"}, []string{"g0", "g1"}),
					MachineState: state.AllocationResourcesMap{
						"gpu":  {"g0": nil, "g1": preallocState("new-pod", "container")},
						"rdma": {"r0": nil, "r1": resourceStateWithOwners(annotationKey, fmt.Sprint(sharedOwner))},
					},
				}
				ctx.GPUQRMPluginConfig.EnableHybridAccompanyResourceAllocation = true
				ctx.GPUQRMPluginConfig.AccompanyResourceSharedAnnotationKey = annotationKey
				topology, err := ctx.DeviceTopologyRegistry.GetDeviceTopology("rdma")
				require.NoError(t, err)
				device := topology.Devices["r1"]
				device.Health = v1alpha1.Healthy
				topology.Devices["r1"] = device
				require.NoError(t, ctx.DeviceTopologyRegistry.SetDeviceTopology("rdma", topology))

				strategy := allocation.NewGenericAllocationStrategy("rdma", nil,
					[]allocate.FilteringStrategy{canonical.NewCanonicalStrategy(), NewAccompanyResourceStrategy()},
					noop.NewNoopSortingStrategy(), NewAccompanyResourceStrategy())
				result, err := strategy.Allocate(ctx)
				require.NoError(t, err)
				require.True(t, result.Success)
				if sharedRequest && sharedOwner {
					require.Equal(t, []string{"r1"}, result.AllocatedDevices)
				} else {
					require.Empty(t, result.AllocatedDevices)
				}
			})
		}
	}
}
