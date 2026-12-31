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

package manager

import (
	"testing"

	"github.com/stretchr/testify/require"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

type identityDeviceMapper struct{}

func (*identityDeviceMapper) TargetResourceName() string { return "rdma" }

func (*identityDeviceMapper) MapToTargetDevices(_ *allocate.AllocationContext, devices []string) ([]string, error) {
	return devices, nil
}

func (*identityDeviceMapper) FilterSourceDevices(_ *allocate.AllocationContext, _ []string, devices []string) ([]string, error) {
	return devices, nil
}

func TestAllocateDevicesUsingStrategyOptions(t *testing.T) {
	t.Parallel()

	for _, withOptions := range []bool{false, true} {
		withOptions := withOptions
		name := "without options"
		if withOptions {
			name = "with options"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry := machine.NewDeviceTopologyRegistry(metrics.DummyMetrics{})
			registry.RegisterDeviceTopologyProvider("option-test-gpu", machine.NewDeviceTopologyProvider())
			require.NoError(t, registry.SetDeviceTopology("option-test-gpu", &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{"g0": {Health: pluginapi.Healthy, NumaNodes: []int{0}}},
			}))
			resourceReq := &pluginapi.ResourceRequest{Annotations: map[string]string{}}
			deviceReq := &pluginapi.DeviceRequest{
				DeviceName: "option-test-gpu", DeviceRequest: 1, AvailableDevices: []string{"g0"},
				Hint: &pluginapi.TopologyHint{Nodes: []uint64{0}},
			}
			deviceMapper := &identityDeviceMapper{}
			var options []func(*allocate.AllocationContext)
			var captured *allocate.AllocationContext
			if withOptions {
				options = []func(*allocate.AllocationContext){
					func(ctx *allocate.AllocationContext) {
						ctx.DeviceMapper = deviceMapper
					},
					func(ctx *allocate.AllocationContext) { captured = ctx },
				}
			}
			result, err := AllocateDevicesUsingStrategy(resourceReq, deviceReq, registry,
				qrm.NewGPUQRMPluginConfig(), metrics.DummyMetrics{}, nil,
				state.AllocationResourcesMap{}, "shared_cores", "option-test-gpu", "",
				map[string]string{"option-test-gpu": "gpu"}, options...)
			require.NoError(t, err)
			require.True(t, result.Success)
			require.Equal(t, []string{"g0"}, result.AllocatedDevices)
			if withOptions {
				require.NotNil(t, captured)
				require.Equal(t, "rdma", captured.DeviceMapper.TargetResourceName())
				require.Same(t, deviceMapper, captured.DeviceMapper)
				require.Same(t, resourceReq, captured.ResourceReq)
				require.Same(t, deviceReq, captured.DeviceReq)
				require.Equal(t, machine.NewCPUSet(0), captured.HintNodes)
			}
		})
	}
}
