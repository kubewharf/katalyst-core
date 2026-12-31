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
	"testing"

	"github.com/stretchr/testify/require"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	gpuconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func newDeviceMapperTestRegistry(t *testing.T) *machine.DeviceTopologyRegistry {
	t.Helper()
	registry := machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{})
	registry.RegisterDeviceTopologyProvider("gpu", machine.NewDeviceTopologyProvider())
	registry.RegisterDeviceTopologyProvider("rdma", machine.NewDeviceTopologyProvider())
	require.NoError(t, registry.SetDeviceTopology("gpu", &machine.DeviceTopology{
		Devices: map[string]machine.DeviceInfo{
			"g0": {Health: pluginapi.Healthy, NumaNodes: []int{0}},
			"g1": {Health: pluginapi.Healthy, NumaNodes: []int{1}},
			"g2": {Health: pluginapi.Healthy, NumaNodes: []int{2}},
		},
	}))
	require.NoError(t, registry.SetDeviceTopology("rdma", &machine.DeviceTopology{
		Devices: map[string]machine.DeviceInfo{
			"r0": {Health: pluginapi.Healthy, NumaNodes: []int{0}},
			"r1": {Health: pluginapi.Healthy, NumaNodes: []int{1}},
			"r2": {Health: pluginapi.Unhealthy, NumaNodes: []int{2}},
		},
	}))
	return registry
}

func TestNUMAAffinityDeviceMapper(t *testing.T) {
	t.Parallel()
	registry := newDeviceMapperTestRegistry(t)
	deviceMapper, err := NewNUMAAffinityDeviceMapper(registry, "gpu", "rdma")
	require.NoError(t, err)
	require.Equal(t, "rdma", deviceMapper.TargetResourceName())
	targetDevices, err := deviceMapper.MapToTargetDevices(nil, []string{"g1", "g0", "g2", "g0", "unknown"})
	require.NoError(t, err)
	require.Equal(t, []string{"r0", "r1"}, targetDevices)
	original := []string{"g1", "g0", "g2"}
	result, err := deviceMapper.FilterSourceDevices(nil, original, []string{"r0", "r1", "unrelated"})
	require.NoError(t, err)
	require.Equal(t, []string{"g1", "g0"}, result)
	require.Equal(t, []string{"g1", "g0", "g2"}, original)
	result, err = deviceMapper.FilterSourceDevices(nil, []string{"g0"}, []string{"r1"})
	require.NoError(t, err)
	require.Empty(t, result)
	targetDevices, err = deviceMapper.MapToTargetDevices(nil, nil)
	require.NoError(t, err)
	require.Empty(t, targetDevices)
}

func TestNUMAAffinityDeviceMapperCachesTopology(t *testing.T) {
	t.Parallel()
	registry := newDeviceMapperTestRegistry(t)
	deviceMapper, err := NewNUMAAffinityDeviceMapper(registry, "gpu", "rdma")
	require.NoError(t, err)
	require.NoError(t, registry.SetDeviceTopology("rdma", &machine.DeviceTopology{
		Devices: map[string]machine.DeviceInfo{"r3": {Health: pluginapi.Healthy, NumaNodes: []int{0}}},
	}))
	for i := 0; i < 3; i++ {
		targetDevices, err := deviceMapper.MapToTargetDevices(nil, []string{"g0"})
		require.NoError(t, err)
		require.Equal(t, []string{"r0"}, targetDevices)
		result, err := deviceMapper.FilterSourceDevices(nil, []string{"g0"}, targetDevices)
		require.NoError(t, err)
		require.Equal(t, []string{"g0"}, result)
	}
	fresh, err := NewNUMAAffinityDeviceMapper(registry, "gpu", "rdma")
	require.NoError(t, err)
	targetDevices, err := fresh.MapToTargetDevices(nil, []string{"g0"})
	require.NoError(t, err)
	require.Equal(t, []string{"r3"}, targetDevices)
}

func TestNUMAAffinityDeviceMapperMissingTopology(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"gpu", "rdma"} {
		resource := resource
		t.Run(resource, func(t *testing.T) {
			t.Parallel()
			registry := machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{})
			if resource == "rdma" {
				registry.RegisterDeviceTopologyProvider("gpu", machine.NewDeviceTopologyProvider())
				require.NoError(t, registry.SetDeviceTopology("gpu", &machine.DeviceTopology{}))
			}
			_, err := NewNUMAAffinityDeviceMapper(registry, "gpu", "rdma")
			require.ErrorContains(t, err, resource)
		})
	}
}

func TestAccompanyResourceFilterDeviceMapper(t *testing.T) {
	t.Parallel()
	registry := newDeviceMapperTestRegistry(t)
	deviceMapper, err := NewNUMAAffinityDeviceMapper(registry, "gpu", "rdma")
	require.NoError(t, err)
	ctx := &allocate.AllocationContext{
		ResourceName: "gpu", DeviceMapper: deviceMapper,
		ResourceReq:            &pluginapi.ResourceRequest{Annotations: map[string]string{"shared": "true"}},
		DeviceReq:              &pluginapi.DeviceRequest{DeviceName: "gpu", DeviceRequest: 1},
		DeviceTopologyRegistry: registry, DeviceNameToTypeMap: map[string]string{"gpu": gpuconsts.GPUDeviceType, "rdma": gpuconsts.RDMADeviceType},
		GPUQRMPluginConfig: &qrm.GPUQRMPluginConfig{
			EnableHybridAccompanyResourceAllocation: true, AccompanyResourceSharedAnnotationKey: "shared",
		},
	}
	// Exclusively owned r0 rejects g0; shared r1 permits g1. Unhealthy r2 rejects g2.
	ctx.MachineState = state.AllocationResourcesMap{gpuconsts.RDMADeviceType: {
		"r0": resourceStateWithOwners("shared", "false"),
		"r1": resourceStateWithOwners("shared", "true"),
	}}
	filtered, err := NewAccompanyResourceStrategy().Filter(ctx, []string{"g0", "g1", "g2"})
	require.NoError(t, err)
	require.Equal(t, []string{"g1"}, filtered)
	filtered, err = NewAccompanyResourceStrategy().Filter(ctx, []string{"g0"})
	require.NoError(t, err)
	require.Empty(t, filtered)
	ctx.DeviceMapper = nil
	ctx.MachineState[gpuconsts.GPUDeviceType] = state.AllocationMap{
		"g0": resourceStateWithOwners("shared", "false"),
		"g2": nil,
	}
	filtered, err = NewAccompanyResourceStrategy().Filter(ctx, []string{"g2", "g0"})
	require.NoError(t, err)
	require.Equal(t, []string{"g2"}, filtered)
}
