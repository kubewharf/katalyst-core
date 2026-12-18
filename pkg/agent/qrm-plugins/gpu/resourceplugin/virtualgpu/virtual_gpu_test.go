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

package virtualgpu

import (
	"context"
	"testing"

	cadvisorapi "github.com/google/cadvisor/info/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	deviceplugin "k8s.io/kubelet/pkg/apis/deviceplugin/v1alpha"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	"github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	"github.com/kubewharf/katalyst-api/pkg/consts"
	katalyst_base "github.com/kubewharf/katalyst-core/cmd/base"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/baseplugin"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/customdeviceplugin/gpu"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm/statedirectory"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"google.golang.org/protobuf/testing/protocmp"
)

func generateTestConfiguration(t *testing.T) *config.Configuration {
	conf := config.NewConfiguration()
	tmpDir := t.TempDir()
	conf.QRMPluginSocketDirs = []string{tmpDir}
	conf.CheckpointManagerDir = tmpDir
	conf.KubeletDevicePluginPath = tmpDir

	return conf
}

func generateTestGenericContext(t *testing.T, conf *config.Configuration) *agent.GenericContext {
	genericCtx, err := katalyst_base.GenerateFakeGenericContext([]runtime.Object{})
	if err != nil {
		t.Fatalf("unable to generate test generic context: %v", err)
	}

	metaServer, err := metaserver.NewMetaServer(genericCtx.Client, metrics.DummyMetrics{}, conf)
	if err != nil {
		t.Fatalf("unable to generate test meta server: %v", err)
	}

	metaServer.CPUTopology = &machine.CPUTopology{
		NumNUMANodes: 2,
		NumSockets:   2,
		NUMAToCPUs: map[int]machine.CPUSet{
			0: machine.NewCPUSet(0, 1),
			1: machine.NewCPUSet(2, 3),
		},
		CPUDetails: map[int]machine.CPUTopoInfo{
			0: {NUMANodeID: 0},
			1: {NUMANodeID: 0},
			2: {NUMANodeID: 1},
			3: {NUMANodeID: 1},
		},
	}

	metaServer.MachineInfo = &cadvisorapi.MachineInfo{
		Topology: []cadvisorapi.Node{
			{
				Id: 0,
				Cores: []cadvisorapi.Core{
					{SocketID: 0, Id: 0, Threads: []int{0, 4}},
					{SocketID: 0, Id: 1, Threads: []int{1, 5}},
					{SocketID: 0, Id: 2, Threads: []int{2, 6}},
					{SocketID: 0, Id: 3, Threads: []int{3, 7}},
				},
			},
			{
				Id: 1,
				Cores: []cadvisorapi.Core{
					{SocketID: 1, Id: 4, Threads: []int{8, 12}},
					{SocketID: 1, Id: 5, Threads: []int{9, 13}},
					{SocketID: 1, Id: 6, Threads: []int{10, 14}},
					{SocketID: 1, Id: 7, Threads: []int{11, 15}},
				},
			},
		},
	}

	agentCtx := &agent.GenericContext{
		GenericContext: genericCtx,
		MetaServer:     metaServer,
		PluginManager:  nil,
	}

	agentCtx.MetaServer = metaServer
	return agentCtx
}

func makeTestBasePlugin(t *testing.T) *baseplugin.BasePlugin {
	conf := generateTestConfiguration(t)
	agentCtx := generateTestGenericContext(t, conf)

	tmpDir := t.TempDir()
	conf.StateDirectoryConfiguration = &statedirectory.StateDirectoryConfiguration{
		StateFileDirectory: tmpDir,
	}
	conf.GPUDeviceNames = []string{"test-gpu"}
	conf.GPUMemoryAllocatablePerGPU = *resource.NewQuantity(10, resource.DecimalSI)
	conf.MilliGPUAllocatablePerGPU = *resource.NewQuantity(1000, resource.DecimalSI)

	basePlugin, err := baseplugin.NewBasePlugin(agentCtx, conf, metrics.DummyMetrics{})
	assert.NoError(t, err)

	gpu.NewGPUDevicePlugin(basePlugin)

	stateImpl, err := state.NewCheckpointState(conf.StateDirectoryConfiguration, conf.QRMPluginsConfiguration, "test", "test-policy", state.NewDefaultResourceStateGeneratorRegistry(), true, metrics.DummyMetrics{})
	assert.NoError(t, err)

	basePlugin.SetState(stateImpl)

	return basePlugin
}

func TestVirtualGPUPlugin_GetTopologyHints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                   string
		podUID                 string
		containerName          string
		req                    *pluginapi.ResourceRequest
		allocationInfo         *state.AllocationInfo
		allocationInfoMap      map[v1.ResourceName]*state.AllocationInfo // add allocationInfoMap for multiple resources
		allocationResourcesMap *state.AllocationResourcesMap
		deviceTopology         *machine.DeviceTopology
		prefersSpreading       bool
		expectedErr            bool
		expectedResp           *pluginapi.ResourceHintsResponse
	}{
		{
			name:          "cannot allocate to the same device name",
			podUID:        "test-pod",
			containerName: "test-container",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod",
				ContainerName: "test-container",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 8,
					"test-gpu":                       2,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod1": {
								"container1": {
									DeviceName: "test-gpu",
									AllocatedAllocation: state.Allocation{
										Quantity: 1,
									},
								},
							},
						},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod",
				ContainerName: "test-container",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{1}, // numa node 1 is preferred as numa node 0 has same device that is already occupied
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "existing pod allocation",
			podUID:        "test-pod-1",
			containerName: "test-container-1",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-1",
				ContainerName: "test-container-1",
				Annotations: map[string]string{
					"numa_binding": "true",
				},
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 10,
					"test-gpu":                       2,
				},
			},
			allocationInfo: &state.AllocationInfo{
				AllocatedAllocation: state.Allocation{
					Quantity:  100,
					NUMANodes: []int{0, 1},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-1",
				ContainerName: "test-container-1",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0, 1},
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "calculate a new hint when there is no existing allocation",
			podUID:        "test-pod-2",
			containerName: "test-container-2",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-2",
				ContainerName: "test-container-2",
				Annotations: map[string]string{
					"numa_binding": "true",
				},
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					"test-gpu":                       2,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				consts.ResourceGPUMemory: {
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-3": {
								"container-3": {
									DeviceName: "another-gpu", // can be in the same gpu if the gpu is of a different device name
									AllocatedAllocation: state.Allocation{
										Quantity: 2,
									},
								},
							},
						},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-2",
				ContainerName: "test-container-2",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0},
								Preferred: false,
							},
							{
								Nodes:     []uint64{1}, // numa node 1 is preferred because it has already been allocated to another pod
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "not enough resources to allocate, no hints",
			podUID:        "test-pod-3",
			containerName: "test-container-3",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-3",
				ContainerName: "test-container-3",
				Annotations: map[string]string{
					"numa_binding": "true",
				},
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 100,
					"test-gpu":                       2,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{
										Quantity: 4,
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{
										Quantity: 4,
									},
								},
							},
						},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{
										Quantity: 4,
									},
								},
							},
						},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{
										Quantity: 4,
									},
								},
							},
						},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedErr: true,
		},
		{
			name:          "multiple gpu resource names requested",
			podUID:        "test-pod-4",
			containerName: "test-container-4",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-4",
				ContainerName: "test-container-4",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					"test-gpu-1":                     1,
					"test-gpu-2":                     1,
				},
			},
			expectedErr: true,
		},
		{
			name:             "packing mode - all resources agree on same numa",
			podUID:           "test-pod-pack",
			containerName:    "test-container-pack",
			prefersSpreading: false,
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-pack",
				ContainerName: "test-container-pack",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  2,
										NUMANodes: []int{0},
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  500,
										NUMANodes: []int{0},
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-pack",
				ContainerName: "test-container-pack",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes: []uint64{0},
								// Node 0 has gpu-0 which is partially allocated.
								// Packing mode evaluates optimal GPUs (those with maximum allocation).
								// Since gpu-0 is optimal and belongs to Node 0, Node 0 is marked as preferred.
								Preferred: true,
							},
							{
								Nodes: []uint64{1},
								// Node 1 only has empty GPUs (gpu-1, gpu-3), which are not optimal in packing mode.
								Preferred: false,
							},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes: []uint64{0},
								// Node 0 has gpu-0 which is partially allocated.
								// Packing mode evaluates optimal GPUs (those with maximum allocation).
								// Since gpu-0 is optimal and belongs to Node 0, Node 0 is marked as preferred.
								Preferred: true,
							},
							{
								Nodes: []uint64{1},
								// Node 1 only has empty GPUs (gpu-1, gpu-3), which are not optimal in packing mode.
								Preferred: false,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:             "spreading mode - all resources agree on same numa",
			podUID:           "test-pod-spread",
			containerName:    "test-container-spread",
			prefersSpreading: true,
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-spread",
				ContainerName: "test-container-spread",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  2,
										NUMANodes: []int{0},
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  500,
										NUMANodes: []int{0},
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-spread",
				ContainerName: "test-container-spread",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes: []uint64{0},
								// Although gpu-0 on Node 0 is occupied, gpu-2 on Node 0 is fully empty.
								// Spreading mode evaluates optimal GPUs (those with minimum allocation, i.e., 0).
								// Since gpu-2 is optimal and belongs to Node 0, Node 0 is marked as preferred.
								Preferred: true,
							},
							{
								Nodes: []uint64{1},
								// Both gpu-1 and gpu-3 on Node 1 are fully empty, so they are optimal GPUs.
								// Thus Node 1 is also marked as preferred.
								Preferred: true,
							},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes: []uint64{0},
								// Although gpu-0 on Node 0 is occupied, gpu-2 on Node 0 is fully empty.
								// Spreading mode evaluates optimal GPUs (those with minimum allocation, i.e., 0).
								// Since gpu-2 is optimal and belongs to Node 0, Node 0 is marked as preferred.
								Preferred: true,
							},
							{
								Nodes: []uint64{1},
								// Both gpu-1 and gpu-3 on Node 1 are fully empty, so they are optimal GPUs.
								// Thus Node 1 is also marked as preferred.
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "allocation info length mismatch (6a)",
			podUID:        "test-pod-mismatch",
			containerName: "test-container-mismatch",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-mismatch",
				ContainerName: "test-container-mismatch",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			allocationInfoMap: map[v1.ResourceName]*state.AllocationInfo{
				consts.ResourceGPUMemory: {
					AllocatedAllocation: state.Allocation{
						Quantity:  4,
						NUMANodes: []int{0},
					},
				}, // no ResourceMilliGPU allocation info!
			},
			expectedErr: true,
		},
		{
			name:          "all requested resources have allocation info (6c)",
			podUID:        "test-pod-all-ai",
			containerName: "test-container-all-ai",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-all-ai",
				ContainerName: "test-container-all-ai",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			allocationInfoMap: map[v1.ResourceName]*state.AllocationInfo{
				consts.ResourceGPUMemory: {
					AllocatedAllocation: state.Allocation{
						Quantity:  4,
						NUMANodes: []int{0},
					},
				},
				consts.ResourceMilliGPU: {
					AllocatedAllocation: state.Allocation{
						Quantity:  500,
						NUMANodes: []int{0},
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-all-ai",
				ContainerName: "test-container-all-ai",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0},
								Preferred: true,
							},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0},
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "no clear cut best numa across different resources",
			podUID:        "test-pod-no-clear-best",
			containerName: "test-container-no-clear-best",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-no-clear-best",
				ContainerName: "test-container-no-clear-best",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  2,
										NUMANodes: []int{0},
									},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{
										Quantity:  500,
										NUMANodes: []int{1},
									},
								},
							},
						},
					},
					"gpu-2": {
						PodEntries: map[string]state.ContainerEntries{},
					},
					"gpu-3": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-3": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-no-clear-best",
				ContainerName: "test-container-no-clear-best",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0},
								Preferred: true,
							},
							{
								Nodes:     []uint64{1},
								Preferred: true,
							},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{
								Nodes:     []uint64{0},
								Preferred: true,
							},
							{
								Nodes:     []uint64{1},
								Preferred: true,
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "multiple NUMA nodes simultaneously optimal",
			podUID:        "test-pod-multi-optimal",
			containerName: "test-container-multi-optimal",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-multi-optimal",
				ContainerName: "test-container-multi-optimal",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 2,
					string(consts.ResourceMilliGPU):  200,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{Quantity: 4},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{Quantity: 4},
								},
							},
						},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{Quantity: 400},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-2": {
								"container-2": {
									AllocatedAllocation: state.Allocation{Quantity: 400},
								},
							},
						},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-multi-optimal",
				ContainerName: "test-container-multi-optimal",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{Nodes: []uint64{0}, Preferred: true},
							{Nodes: []uint64{1}, Preferred: true},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{Nodes: []uint64{0}, Preferred: true},
							{Nodes: []uint64{1}, Preferred: true},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "cross NUMA single GPU",
			podUID:        "test-pod-cross-numa",
			containerName: "test-container-cross-numa",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-cross-numa",
				ContainerName: "test-container-cross-numa",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 2,
					string(consts.ResourceMilliGPU):  200,
				},
			},
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						PodEntries: map[string]state.ContainerEntries{
							"pod-1": {
								"container-1": {
									AllocatedAllocation: state.Allocation{Quantity: 4},
								},
							},
						},
					},
					"gpu-1": {
						PodEntries: map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0, 1},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedResp: &pluginapi.ResourceHintsResponse{
				PodUid:        "test-pod-cross-numa",
				ContainerName: "test-container-cross-numa",
				ResourceName:  string(consts.ResourceGPUMemory),
				ResourceHints: map[string]*pluginapi.ListOfTopologyHints{
					string(consts.ResourceGPUMemory): {
						Hints: []*pluginapi.TopologyHint{
							{Nodes: []uint64{0}, Preferred: true},
							{Nodes: []uint64{1}, Preferred: true},
						},
					},
					string(consts.ResourceMilliGPU): {
						Hints: []*pluginapi.TopologyHint{
							{Nodes: []uint64{0}, Preferred: true},
							{Nodes: []uint64{1}, Preferred: true},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name:          "milligpu requested with physical gpu (error)",
			podUID:        "test-pod-milligpu-with-gpu",
			containerName: "test-container-milligpu-with-gpu",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-milligpu-with-gpu",
				ContainerName: "test-container-milligpu-with-gpu",
				ResourceRequests: map[string]float64{
					"test-gpu":                       1,
					string(consts.ResourceGPUMemory): 4,
					string(consts.ResourceMilliGPU):  500,
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedErr: true,
		},
		{
			name:          "per GPU requested quantity exceeds allocatable (error)",
			podUID:        "test-pod-too-much",
			containerName: "test-container-too-much",
			req: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-too-much",
				ContainerName: "test-container-too-much",
				ResourceRequests: map[string]float64{
					"test-gpu":                       1,
					string(consts.ResourceGPUMemory): 20, // allocatable per GPU is 8
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			basePlugin.Conf.VirtualGPUPrefersSpreading = tt.prefersSpreading
			resourcePlugin := NewVirtualGPUPlugin(basePlugin)

			gpuComputePlugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			assert.True(t, ok)

			if tt.allocationInfo != nil {
				basePlugin.GetState().SetAllocationInfo(consts.ResourceGPUMemory, tt.podUID, tt.containerName, tt.allocationInfo, false)
			}
			if tt.allocationInfoMap != nil {
				for resName, ai := range tt.allocationInfoMap {
					basePlugin.GetState().SetAllocationInfo(resName, tt.podUID, tt.containerName, ai, false)
				}
			}

			if tt.allocationResourcesMap != nil {
				basePlugin.GetState().SetMachineState(*tt.allocationResourcesMap, false)
			}

			if tt.deviceTopology != nil {
				err := basePlugin.DeviceTopologyRegistry.SetDeviceTopology("test-gpu", tt.deviceTopology)
				assert.NoError(t, err)
			}

			resp, err := gpuComputePlugin.GetTopologyHints(context.Background(), tt.req)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResp, resp)
			}
		})
	}
}

func TestVirtualGPUPlugin_Allocate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                       string
		resourceReq                *pluginapi.ResourceRequest
		deviceReq                  *pluginapi.DeviceRequest
		allocationInfo             *state.AllocationInfo
		allocationResourcesMap     *state.AllocationResourcesMap
		deviceTopology             *machine.DeviceTopology
		virtualGPUPrefersSpreading bool
		expectedResp               *pluginapi.ResourceAllocationResponse
		expectedErr                bool
		expectedSelectedGPUID      string
	}{
		{
			name: "nil device request returns empty response",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod",
				ContainerName: "test-container",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					"test-gpu":                       2,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod",
				ContainerName: "test-container",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name: "no gpu memory or milligpu request returns empty response",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-no-gpu-resources",
				ContainerName: "test-container-no-gpu-resources",
				ResourceRequests: map[string]float64{
					"test-gpu": 2,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod-no-gpu-resources",
				ContainerName: "test-container-no-gpu-resources",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
			},
		},
		{
			name: "existing allocation",
			resourceReq: &pluginapi.ResourceRequest{
				ResourceName:  string(consts.ResourceGPUMemory),
				PodUid:        "test-pod1",
				ContainerName: "test-container1",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					"test-gpu":                       2,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationInfo: &state.AllocationInfo{
				AllocatedAllocation: state.Allocation{
					Quantity: 4,
				},
			},
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod1",
				ContainerName: "test-container1",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
				AllocationResult: &pluginapi.ResourceAllocation{
					ResourceAllocation: map[string]*pluginapi.ResourceAllocationInfo{
						string(consts.ResourceGPUMemory): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 4,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
		},
		{
			name: "gpu topology does not exist",
			resourceReq: &pluginapi.ResourceRequest{
				ResourceName:  string(consts.ResourceGPUMemory),
				PodUid:        "test-pod1",
				ContainerName: "test-container1",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 4,
					"test-gpu":                       2,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: &pluginapi.DeviceRequest{
				DeviceName:       "test-gpu",
				ReusableDevices:  nil,
				AvailableDevices: []string{"gpu-0", "gpu-1"},
			},
			expectedErr: true,
		},
		{
			name: "allocate with both gpu compute and milligpu request - spreading mode",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-milligpu-spread",
				ContainerName: "test-container-milligpu-spread",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 2,
					string(consts.ResourceMilliGPU):  500,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 4,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 1,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 4,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 300,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: true,
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod-milligpu-spread",
				PodNamespace:  "",
				PodName:       "",
				ContainerName: "test-container-milligpu-spread",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
				AllocationResult: &pluginapi.ResourceAllocation{
					ResourceAllocation: map[string]*pluginapi.ResourceAllocationInfo{
						string(consts.ResourceGPUMemory): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 2,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
						string(consts.ResourceMilliGPU): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 500,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
			expectedSelectedGPUID: "gpu-1", // gpu-1 is chosen here
			expectedErr:           false,
		},
		{
			name: "allocate with only milligpu request generates device request and continues",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-milligpu-only",
				ContainerName: "test-container-milligpu-only",
				ResourceRequests: map[string]float64{
					string(consts.ResourceMilliGPU): 250,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 4,
						PodEntries:  map[string]state.ContainerEntries{},
					},
					"gpu-1": {
						Allocatable: 4,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: false,
			expectedErr:                false,
		},
		{
			name: "allocate with both gpu compute and milligpu request - packing mode",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-milligpu-pack",
				ContainerName: "test-container-milligpu-pack",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 2,
					string(consts.ResourceMilliGPU):  500,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 4,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 1,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 4,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 300,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: false,
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod-milligpu-pack",
				PodNamespace:  "",
				PodName:       "",
				ContainerName: "test-container-milligpu-pack",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
				AllocationResult: &pluginapi.ResourceAllocation{
					ResourceAllocation: map[string]*pluginapi.ResourceAllocationInfo{
						string(consts.ResourceGPUMemory): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 2,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
						string(consts.ResourceMilliGPU): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 500,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
			expectedSelectedGPUID: "gpu-0",
			expectedErr:           false,
		},
		{
			name: "allocate with no clear-cut GPU - no common GPU",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-no-common",
				ContainerName: "test-container-no-common",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 1,
					string(consts.ResourceMilliGPU):  300,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 4,
						PodEntries:  map[string]state.ContainerEntries{}, // most unallocated for GPU compute here
					},
					"gpu-1": {
						Allocatable: 4,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 3,
									},
								},
							},
						},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 700,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{}, // most unallocated for milligpu here
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: true,
			expectedResp: &pluginapi.ResourceAllocationResponse{
				PodUid:        "test-pod-no-common",
				PodNamespace:  "",
				PodName:       "",
				ContainerName: "test-container-no-common",
				ContainerType: pluginapi.ContainerType_MAIN,
				ResourceName:  string(consts.ResourceGPUMemory),
				AllocationResult: &pluginapi.ResourceAllocation{
					ResourceAllocation: map[string]*pluginapi.ResourceAllocationInfo{
						string(consts.ResourceGPUMemory): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 1,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
						string(consts.ResourceMilliGPU): {
							IsNodeResource:    true,
							IsScalarResource:  true,
							AllocatedQuantity: 300,
							ResourceHints: &pluginapi.ListOfTopologyHints{
								Hints: []*pluginapi.TopologyHint{nil},
							},
						},
					},
				},
				Labels: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
				Annotations: map[string]string{
					"katalyst.kubewharf.io/qos_level": "shared_cores",
				},
			},
			expectedSelectedGPUID: "gpu-0", // should pick first from first resource's list!
			expectedErr:           false,
		},
		{
			name: "allocate filters out gpus with insufficient resources",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-insufficient-filter",
				ContainerName: "test-container-insufficient-filter",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 3,
					string(consts.ResourceMilliGPU):  600,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 10,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 8,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 10,
						PodEntries:  map[string]state.ContainerEntries{},
					},
					"gpu-2": {
						Allocatable: 10,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 500,
									},
								},
							},
						},
					},
					"gpu-2": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-2": {
						NumaNodes: []int{1},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: false,
			expectedSelectedGPUID:      "gpu-2", // gpu-0 lacks memory, gpu-1 lacks milligpu
			expectedErr:                false,
		},
		{
			name: "allocate fails when all gpus have insufficient resources",
			resourceReq: &pluginapi.ResourceRequest{
				PodUid:        "test-pod-insufficient-fail",
				ContainerName: "test-container-insufficient-fail",
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 3,
					string(consts.ResourceMilliGPU):  600,
				},
				ContainerType: pluginapi.ContainerType_MAIN,
			},
			deviceReq: nil,
			allocationResourcesMap: &state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 10,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 8,
									},
								},
							},
						},
					},
					"gpu-1": {
						Allocatable: 10,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
					"gpu-1": {
						Allocatable: 1000,
						PodEntries: map[string]state.ContainerEntries{
							"existing-pod": {
								"existing-container": &state.AllocationInfo{
									AllocationMeta: commonstate.AllocationMeta{
										PodUid:        "existing-pod",
										ContainerName: "existing-container",
									},
									AllocatedAllocation: state.Allocation{
										Quantity: 500,
									},
								},
							},
						},
					},
				},
			},
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
					"gpu-1": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
				},
			},
			virtualGPUPrefersSpreading: false,
			expectedErr:                true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			basePlugin.Conf.VirtualGPUPrefersSpreading = tt.virtualGPUPrefersSpreading

			if tt.deviceTopology != nil {
				basePlugin.DeviceTopologyRegistry.SetDeviceTopology("test-gpu", tt.deviceTopology)
			}

			if tt.allocationResourcesMap != nil {
				basePlugin.GetState().SetMachineState(*tt.allocationResourcesMap, true)
			}

			resourcePlugin := NewVirtualGPUPlugin(basePlugin)

			gpuComputePlugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			assert.True(t, ok)

			if tt.allocationInfo != nil {
				basePlugin.GetState().SetAllocationInfo(consts.ResourceGPUMemory, tt.resourceReq.PodUid, tt.resourceReq.ContainerName, tt.allocationInfo, false)
			}

			resp, err := gpuComputePlugin.Allocate(context.Background(), tt.resourceReq, tt.deviceReq)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				// For allocateWithoutGPUDevices test case with expectedResp, check the response
				if tt.expectedResp != nil {
					assert.Equal(t, tt.expectedResp, resp)
				} else if _, ok := tt.resourceReq.ResourceRequests[string(consts.ResourceMilliGPU)]; ok && tt.deviceReq == nil {
					// For other allocateWithoutGPUDevices test cases, check allocation info in state
					allocationInfoMilliGPU := basePlugin.GetState().GetAllocationInfo(consts.ResourceMilliGPU, tt.resourceReq.PodUid, tt.resourceReq.ContainerName)
					assert.NotNil(t, allocationInfoMilliGPU)

					if _, hasGPUMemory := tt.resourceReq.ResourceRequests[string(consts.ResourceGPUMemory)]; hasGPUMemory {
						allocationInfoGPU := basePlugin.GetState().GetAllocationInfo(consts.ResourceGPUMemory, tt.resourceReq.PodUid, tt.resourceReq.ContainerName)
						assert.NotNil(t, allocationInfoGPU)
					} else {
						if assert.NotNil(t, resp) && assert.NotNil(t, resp.AllocationResult) {
							allocationInfo, ok := resp.AllocationResult.ResourceAllocation[string(consts.ResourceMilliGPU)]
							assert.True(t, ok)
							assert.NotNil(t, allocationInfo)
						}
					}
				} else {
					// For regular test cases, check expected response
					assert.Equal(t, tt.expectedResp, resp)
				}

				// Check expected selected GPU ID if specified
				if tt.expectedSelectedGPUID != "" {
					allocationInfoGPU := basePlugin.GetState().GetAllocationInfo(consts.ResourceGPUMemory, tt.resourceReq.PodUid, tt.resourceReq.ContainerName)
					if assert.NotNil(t, allocationInfoGPU) {
						assert.Equal(t, 1, len(allocationInfoGPU.TopologyAwareAllocations))
						for gpuID := range allocationInfoGPU.TopologyAwareAllocations {
							assert.Equal(t, tt.expectedSelectedGPUID, gpuID)
						}
					}
				}
			}
		})
	}
}

func TestVirtualGPUPlugin_GetTopologyAwareResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		podUID         string
		containerName  string
		allocationInfo *state.AllocationInfo
		expectedResp   map[string]*pluginapi.GetTopologyAwareResourcesResponse
	}{
		{
			name:          "no existing allocation info",
			podUID:        "test-pod",
			containerName: "test-container",
			expectedResp:  nil,
		},
		{
			name:          "existing allocation info",
			podUID:        "test-pod1",
			containerName: "test-container1",
			allocationInfo: &state.AllocationInfo{
				AllocatedAllocation: state.Allocation{
					Quantity:  16,
					NUMANodes: []int{0, 1},
				},
				TopologyAwareAllocations: map[string]state.Allocation{
					"gpu-0": {
						Quantity:  4,
						NUMANodes: []int{0},
					},
					"gpu-1": {
						Quantity:  8,
						NUMANodes: []int{1},
					},
				},
			},
			expectedResp: map[string]*pluginapi.GetTopologyAwareResourcesResponse{
				string(consts.ResourceGPUMemory): {
					PodUid: "test-pod1",
					ContainerTopologyAwareResources: &pluginapi.ContainerTopologyAwareResources{
						ContainerName: "test-container1",
						AllocatedResources: map[string]*pluginapi.TopologyAwareResource{
							string(consts.ResourceGPUMemory): {
								IsNodeResource:             true,
								IsScalarResource:           true,
								AggregatedQuantity:         16,
								OriginalAggregatedQuantity: 16,
								TopologyAwareQuantityList: []*pluginapi.TopologyAwareQuantity{
									{
										ResourceValue: 4,
										Name:          "gpu-0",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 0,
									},
									{
										ResourceValue: 8,
										Name:          "gpu-1",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 1,
									},
								},
								OriginalTopologyAwareQuantityList: []*pluginapi.TopologyAwareQuantity{
									{
										ResourceValue: 4,
										Name:          "gpu-0",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 0,
									},
									{
										ResourceValue: 8,
										Name:          "gpu-1",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 1,
									},
								},
							},
						},
					},
				},
				string(consts.ResourceMilliGPU): {
					PodUid: "test-pod1",
					ContainerTopologyAwareResources: &pluginapi.ContainerTopologyAwareResources{
						ContainerName: "test-container1",
						AllocatedResources: map[string]*pluginapi.TopologyAwareResource{
							string(consts.ResourceMilliGPU): {
								IsNodeResource:             true,
								IsScalarResource:           true,
								AggregatedQuantity:         16,
								OriginalAggregatedQuantity: 16,
								TopologyAwareQuantityList: []*pluginapi.TopologyAwareQuantity{
									{
										ResourceValue: 4,
										Name:          "gpu-0",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 0,
									},
									{
										ResourceValue: 8,
										Name:          "gpu-1",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 1,
									},
								},
								OriginalTopologyAwareQuantityList: []*pluginapi.TopologyAwareQuantity{
									{
										ResourceValue: 4,
										Name:          "gpu-0",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 0,
									},
									{
										ResourceValue: 8,
										Name:          "gpu-1",
										Type:          string(v1alpha1.TopologyTypeGPU),
										Annotations: map[string]string{
											consts.ResourceAnnotationKeyResourceIdentifier: "",
										},
										Node: 1,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			resourcePlugin := NewVirtualGPUPlugin(basePlugin)

			gpuComputePlugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			assert.True(t, ok)

			if tt.allocationInfo != nil {
				basePlugin.GetState().SetAllocationInfo(consts.ResourceGPUMemory, tt.podUID, tt.containerName, tt.allocationInfo, false)
				basePlugin.GetState().SetAllocationInfo(consts.ResourceMilliGPU, tt.podUID, tt.containerName, tt.allocationInfo, false)
			}

			resp, err := gpuComputePlugin.GetTopologyAwareResources(context.Background(), tt.podUID, tt.containerName)
			assert.NoError(t, err)
			assert.Empty(t,
				cmp.Diff(tt.expectedResp, resp,
					protocmp.Transform(),
					protocmp.SortRepeated(func(a, b *pluginapi.TopologyAwareQuantity) bool {
						return a.Name < b.Name
					}),
				),
			)
		})
	}
}

func TestVirtualGPUPlugin_GetTopologyAwareAllocatableResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		deviceTopology *machine.DeviceTopology
		expectedResp   map[string]*pluginapi.AllocatableTopologyAwareResource
		expectedErr    bool
	}{
		{
			name:        "gpu topology does not exist",
			expectedErr: true,
		},
		{
			name: "devices are numa aware",
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						Health:    deviceplugin.Healthy,
						NumaNodes: []int{0},
					},
					"gpu-1": {
						Health:    deviceplugin.Healthy,
						NumaNodes: []int{1},
					},
				},
			},
			expectedResp: map[string]*pluginapi.AllocatableTopologyAwareResource{
				string(consts.ResourceGPUMemory): {
					IsNodeResource:                true,
					IsScalarResource:              true,
					AggregatedAllocatableQuantity: 20,
					TopologyAwareAllocatableQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 10,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          0,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 10,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          1,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
					AggregatedCapacityQuantity: 20,
					TopologyAwareCapacityQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 10,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          0,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 10,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          1,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
				},
				string(consts.ResourceMilliGPU): {
					IsNodeResource:                true,
					IsScalarResource:              true,
					AggregatedAllocatableQuantity: 2000, // 2 GPUs × 1000 milliGPU each
					TopologyAwareAllocatableQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 1000,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          0,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 1000,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          1,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
					AggregatedCapacityQuantity: 2000,
					TopologyAwareCapacityQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 1000,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          0,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 1000,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Node:          1,
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
				},
			},
		},
		{
			name: "devices are not numa aware",
			deviceTopology: &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						Health:    deviceplugin.Healthy,
						NumaNodes: []int{},
					},
					"gpu-1": {
						Health:    deviceplugin.Healthy,
						NumaNodes: []int{},
					},
				},
			},
			expectedResp: map[string]*pluginapi.AllocatableTopologyAwareResource{
				string(consts.ResourceGPUMemory): {
					IsNodeResource:                true,
					IsScalarResource:              true,
					AggregatedAllocatableQuantity: 20,
					TopologyAwareAllocatableQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 10,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 10,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
					AggregatedCapacityQuantity: 20,
					TopologyAwareCapacityQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 10,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 10,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
				},
				string(consts.ResourceMilliGPU): {
					IsNodeResource:                true,
					IsScalarResource:              true,
					AggregatedAllocatableQuantity: 2000, // 2 GPUs × 1000 milliGPU each
					TopologyAwareAllocatableQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 1000,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 1000,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
					AggregatedCapacityQuantity: 2000,
					TopologyAwareCapacityQuantityList: []*pluginapi.TopologyAwareQuantity{
						{
							ResourceValue: 1000,
							Name:          "gpu-0",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
						{
							ResourceValue: 1000,
							Name:          "gpu-1",
							Type:          string(v1alpha1.TopologyTypeGPU),
							Annotations: map[string]string{
								consts.ResourceAnnotationKeyResourceIdentifier: "",
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			resourcePlugin := NewVirtualGPUPlugin(basePlugin)

			gpuComputePlugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			assert.True(t, ok)

			if tt.deviceTopology != nil {
				err := basePlugin.DeviceTopologyRegistry.SetDeviceTopology("test-gpu", tt.deviceTopology)
				assert.NoError(t, err)
			}

			resp, err := gpuComputePlugin.GetTopologyAwareAllocatableResources(context.Background())
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Empty(t,
					cmp.Diff(tt.expectedResp, resp,
						protocmp.Transform(),
						protocmp.SortRepeated(func(a, b *pluginapi.TopologyAwareQuantity) bool {
							return a.Name < b.Name
						}),
					),
				)
			}
		})
	}
}

func TestMarkPreferredNUMANodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		hints              []*pluginapi.TopologyHint
		preferredNUMANodes []int
		expectedHints      []*pluginapi.TopologyHint
	}{
		{
			name: "Match in originally preferred hints",
			hints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: true},
				{Nodes: []uint64{0, 1}, Preferred: false},
			},
			preferredNUMANodes: []int{1},
			expectedHints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: false},
				{Nodes: []uint64{1}, Preferred: true},
				{Nodes: []uint64{0, 1}, Preferred: false},
			},
		},
		{
			name: "Match in originally non-preferred hints only",
			hints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: false},
				{Nodes: []uint64{2}, Preferred: false},
			},
			preferredNUMANodes: []int{1},
			expectedHints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: false},
				{Nodes: []uint64{1}, Preferred: true},
				{Nodes: []uint64{2}, Preferred: false},
			},
		},
		{
			name: "No matches found, keep original preferences",
			hints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: false},
			},
			preferredNUMANodes: []int{2},
			expectedHints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: false},
			},
		},
		{
			name: "Empty preferred nodes, keep original preferences",
			hints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: false},
			},
			preferredNUMANodes: []int{},
			expectedHints: []*pluginapi.TopologyHint{
				{Nodes: []uint64{0}, Preferred: true},
				{Nodes: []uint64{1}, Preferred: false},
			},
		},
		{
			name:               "Empty hints list",
			hints:              []*pluginapi.TopologyHint{},
			preferredNUMANodes: []int{0},
			expectedHints:      []*pluginapi.TopologyHint{},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			markPreferredNUMANodes(tt.hints, tt.preferredNUMANodes)
			assert.Equal(t, tt.expectedHints, tt.hints)
		})
	}
}

func TestVirtualGPUPlugin_calculateEnvVariables(t *testing.T) {
	t.Parallel()

	basePlugin := makeTestBasePlugin(t)
	basePlugin.Conf.VirtualGPUMemoryWeightEnvName = "KUBE_GPU_MEMORY_WEIGHT"
	basePlugin.Conf.VirtualGPUComputeWeightEnvName = "KUBE_GPU_COMPUTE_WEIGHT"
	basePlugin.Conf.VirtualGPUTimesliceEnvName = "KUBE_GPU_TIMESLICE"
	basePlugin.Conf.VirtualGPUTimesliceEnvValue = 1
	basePlugin.Conf.VirtualGPUComputePolicyEnvName = "KUBE_GPU_COMPUTE_POLICY"
	basePlugin.Conf.VirtualGPUComputePolicyEnvValue = 2
	basePlugin.Conf.VirtualGPUVisibleDevicesEnvNames = []string{"NVIDIA_VISIBLE_DEVICES"}
	basePlugin.Conf.VirtualGPUUUIDEnvName = "KUBE_POD_UID"

	resourcePlugin := NewVirtualGPUPlugin(basePlugin)
	plugin, ok := resourcePlugin.(*VirtualGPUPlugin)
	assert.True(t, ok)

	tests := []struct {
		name              string
		resName           v1.ResourceName
		allocatedDevices  []string
		podUID            string
		resQuantityPerGPU float64
		expectedEnvs      map[string]string
	}{
		{
			name:              "gpu memory weight single device",
			resName:           consts.ResourceGPUMemory,
			allocatedDevices:  []string{"gpu-0"},
			podUID:            "test-pod-uid",
			resQuantityPerGPU: 5, // 5 / 10 = 50%
			expectedEnvs: map[string]string{
				"KUBE_GPU_MEMORY_WEIGHT": "gpu-0:50",
			},
		},
		{
			name:              "gpu memory weight multiple devices",
			resName:           consts.ResourceGPUMemory,
			allocatedDevices:  []string{"gpu-0", "gpu-1"},
			podUID:            "test-pod-uid",
			resQuantityPerGPU: 5, // multiple devices -> no weight env
			expectedEnvs:      nil,
		},
		{
			name:              "milligpu weight single device",
			resName:           consts.ResourceMilliGPU,
			allocatedDevices:  []string{"gpu-0"},
			podUID:            "test-pod-uid",
			resQuantityPerGPU: 250, // 250 / 1000 = 25%
			expectedEnvs: map[string]string{
				"KUBE_GPU_COMPUTE_WEIGHT": "gpu-0:25",
				"KUBE_GPU_TIMESLICE":      "1",
				"KUBE_GPU_COMPUTE_POLICY": "2",
				"KUBE_POD_UID":            "test-pod-uid",
				"NVIDIA_VISIBLE_DEVICES":  "gpu-0",
			},
		},
		{
			name:              "milligpu multiple devices",
			resName:           consts.ResourceMilliGPU,
			allocatedDevices:  []string{"gpu-0", "gpu-1"},
			podUID:            "test-pod-uid",
			resQuantityPerGPU: 250,
			expectedEnvs: map[string]string{
				"KUBE_GPU_TIMESLICE":      "1",
				"KUBE_GPU_COMPUTE_POLICY": "2",
				"KUBE_POD_UID":            "test-pod-uid",
				"NVIDIA_VISIBLE_DEVICES":  "gpu-0,gpu-1",
			},
		},
		{
			name:              "unknown resource",
			resName:           v1.ResourceCPU,
			allocatedDevices:  []string{"gpu-0"},
			podUID:            "test-pod-uid",
			resQuantityPerGPU: 1,
			expectedEnvs:      nil,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			envs := plugin.calculateEnvVariables(tt.resName, tt.allocatedDevices, tt.resQuantityPerGPU, tt.podUID)
			assert.Equal(t, tt.expectedEnvs, envs)
		})
	}
}

func TestVirtualGPUPlugin_shouldSkipEnvInjection(t *testing.T) {
	t.Parallel()

	annotationKey := "example.com/disable-gpu-envs"

	tests := []struct {
		name        string
		configured  string
		annotations map[string]string
		expected    bool
	}{
		{
			name:       "empty configured key",
			configured: "",
			annotations: map[string]string{
				annotationKey: disableEnvsInjectionAnnotationValue,
			},
			expected: false,
		},
		{
			name:        "nil annotations",
			configured:  annotationKey,
			annotations: nil,
			expected:    false,
		},
		{
			name:       "annotation absent",
			configured: annotationKey,
			annotations: map[string]string{
				"other-key": disableEnvsInjectionAnnotationValue,
			},
			expected: false,
		},
		{
			name:       "annotation false",
			configured: annotationKey,
			annotations: map[string]string{
				annotationKey: "false",
			},
			expected: false,
		},
		{
			name:       "annotation true",
			configured: annotationKey,
			annotations: map[string]string{
				annotationKey: disableEnvsInjectionAnnotationValue,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			resourcePlugin := NewVirtualGPUPlugin(basePlugin)
			plugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			if !assert.True(t, ok) {
				return
			}

			plugin.Conf.VirtualGPUDisableEnvsInjectionAnnotationKey = tt.configured

			req := &pluginapi.ResourceRequest{
				Annotations: tt.annotations,
			}

			assert.Equal(t, tt.expected, plugin.shouldSkipEnvInjection(req))
		})
	}
}

func TestVirtualGPUPlugin_Allocate_DisableEnvInjectionAnnotation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                    string
		annotations             map[string]string
		expectResourceEnvsEmpty bool
	}{
		{
			name:                    "annotation absent keeps env injection",
			annotations:             nil,
			expectResourceEnvsEmpty: false,
		},
		{
			name: "annotation true disables env injection",
			annotations: map[string]string{
				"example.com/disable-gpu-envs": disableEnvsInjectionAnnotationValue,
			},
			expectResourceEnvsEmpty: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			basePlugin.Conf.VirtualGPUDisableEnvsInjectionAnnotationKey = "example.com/disable-gpu-envs"
			basePlugin.Conf.VirtualGPUMemoryWeightEnvName = "KUBE_GPU_MEMORY_WEIGHT"
			basePlugin.Conf.VirtualGPUComputeWeightEnvName = "KUBE_GPU_COMPUTE_WEIGHT"
			basePlugin.Conf.VirtualGPUTimesliceEnvName = "KUBE_GPU_TIMESLICE"
			basePlugin.Conf.VirtualGPUTimesliceEnvValue = 1
			basePlugin.Conf.VirtualGPUComputePolicyEnvName = "KUBE_GPU_COMPUTE_POLICY"
			basePlugin.Conf.VirtualGPUComputePolicyEnvValue = 2
			basePlugin.Conf.VirtualGPUVisibleDevicesEnvNames = []string{"NVIDIA_VISIBLE_DEVICES"}
			basePlugin.Conf.VirtualGPUUUIDEnvName = "KUBE_POD_UID"

			err := basePlugin.DeviceTopologyRegistry.SetDeviceTopology("test-gpu", &machine.DeviceTopology{
				Devices: map[string]machine.DeviceInfo{
					"gpu-0": {
						NumaNodes: []int{0},
						Health:    deviceplugin.Healthy,
					},
				},
			})
			assert.NoError(t, err)

			basePlugin.GetState().SetMachineState(state.AllocationResourcesMap{
				"gpu_device": {},
				consts.ResourceGPUMemory: {
					"gpu-0": {
						Allocatable: 10,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
				consts.ResourceMilliGPU: {
					"gpu-0": {
						Allocatable: 1000,
						PodEntries:  map[string]state.ContainerEntries{},
					},
				},
			}, true)

			resourcePlugin := NewVirtualGPUPlugin(basePlugin)
			plugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			if !assert.True(t, ok) {
				return
			}

			resp, err := plugin.Allocate(context.Background(), &pluginapi.ResourceRequest{
				PodUid:        "test-pod-env-gate",
				ContainerName: "test-container-env-gate",
				ContainerType: pluginapi.ContainerType_MAIN,
				Hint:          &pluginapi.TopologyHint{Nodes: []uint64{0}},
				Annotations:   tt.annotations,
				ResourceRequests: map[string]float64{
					string(consts.ResourceGPUMemory): 5,
					string(consts.ResourceMilliGPU):  250,
				},
			}, nil)
			assert.NoError(t, err)
			if !assert.NotNil(t, resp) || !assert.NotNil(t, resp.AllocationResult) {
				return
			}

			gpuMemoryAllocation, ok := resp.AllocationResult.ResourceAllocation[string(consts.ResourceGPUMemory)]
			if !assert.True(t, ok) || !assert.NotNil(t, gpuMemoryAllocation) {
				return
			}
			milliGPUAllocation, ok := resp.AllocationResult.ResourceAllocation[string(consts.ResourceMilliGPU)]
			if !assert.True(t, ok) || !assert.NotNil(t, milliGPUAllocation) {
				return
			}

			expectedMemoryEnvs := map[string]string{
				"KUBE_GPU_MEMORY_WEIGHT": "gpu-0:50",
			}
			expectedMilliGPUEnvs := map[string]string{
				"KUBE_GPU_COMPUTE_WEIGHT": "gpu-0:25",
				"KUBE_GPU_TIMESLICE":      "1",
				"KUBE_GPU_COMPUTE_POLICY": "2",
				"KUBE_POD_UID":            "test-pod-env-gate",
				"NVIDIA_VISIBLE_DEVICES":  "gpu-0",
			}

			if tt.expectResourceEnvsEmpty {
				assert.Nil(t, gpuMemoryAllocation.Envs)
				assert.Nil(t, milliGPUAllocation.Envs)
			} else {
				assert.Equal(t, expectedMemoryEnvs, gpuMemoryAllocation.Envs)
				assert.Equal(t, expectedMilliGPUEnvs, milliGPUAllocation.Envs)
			}
		})
	}
}

func TestVirtualGPUPlugin_injectWeightEnvVariable(t *testing.T) {
	t.Parallel()

	basePlugin := makeTestBasePlugin(t)
	resourcePlugin := NewVirtualGPUPlugin(basePlugin)
	plugin, ok := resourcePlugin.(*VirtualGPUPlugin)
	if !assert.True(t, ok) {
		return
	}

	tests := []struct {
		name              string
		resName           v1.ResourceName
		defaultEnvName    string
		envNames          []string
		allocatedDevices  []string
		resQuantityPerGPU float64
		expected          map[string]string
	}{
		{
			name:              "single list entry receives value",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "LEGACY_MEM",
			envNames:          []string{"FOO"},
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 5, // 5 / 10 = 50%
			expected:          map[string]string{"FOO": "gpu-0:50"},
		},
		{
			name:              "multiple list entries all receive same value",
			resName:           consts.ResourceMilliGPU,
			defaultEnvName:    "LEGACY_COMP",
			envNames:          []string{"FOO", "BAR"},
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 250, // 250 / 1000 = 25%
			expected: map[string]string{
				"FOO": "gpu-0:25",
				"BAR": "gpu-0:25",
			},
		},
		{
			name:              "non-empty list overrides default env name",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "LEGACY_MEM",
			envNames:          []string{"FOO"},
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 5,
			expected:          map[string]string{"FOO": "gpu-0:50"},
		},
		{
			name:              "empty list falls back to default env name",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "LEGACY_MEM",
			envNames:          nil,
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 5,
			expected:          map[string]string{"LEGACY_MEM": "gpu-0:50"},
		},
		{
			name:              "empty list and empty default injects nothing",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "",
			envNames:          nil,
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 5,
			expected:          map[string]string{},
		},
		{
			name:              "empty entries in list are skipped",
			resName:           consts.ResourceMilliGPU,
			defaultEnvName:    "LEGACY_COMP",
			envNames:          []string{"FOO", "", "BAR"},
			allocatedDevices:  []string{"gpu-0"},
			resQuantityPerGPU: 250,
			expected: map[string]string{
				"FOO": "gpu-0:25",
				"BAR": "gpu-0:25",
			},
		},
		{
			name:              "multiple allocated devices skips injection",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "LEGACY_MEM",
			envNames:          []string{"FOO"},
			allocatedDevices:  []string{"gpu-0", "gpu-1"},
			resQuantityPerGPU: 5,
			expected:          map[string]string{},
		},
		{
			name:              "zero allocated devices skips injection",
			resName:           consts.ResourceGPUMemory,
			defaultEnvName:    "LEGACY_MEM",
			envNames:          []string{"FOO"},
			allocatedDevices:  nil,
			resQuantityPerGPU: 5,
			expected:          map[string]string{},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			envs := map[string]string{}
			plugin.injectWeightEnvVariable(envs, tt.resName, tt.defaultEnvName, tt.envNames, tt.allocatedDevices, tt.resQuantityPerGPU)
			assert.Equal(t, tt.expected, envs)
		})
	}
}

func TestVirtualGPUPlugin_injectMemoryAndComputeEnvNamesLists(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		memoryEnvName   string
		memoryEnvNames  []string
		computeEnvName  string
		computeEnvNames []string
		expectedMemory  map[string]string
		expectedCompute map[string]string
	}{
		{
			name:            "lists take precedence and inject every entry",
			memoryEnvName:   "LEGACY_MEM",
			memoryEnvNames:  []string{"MEM_A", "MEM_B"},
			computeEnvName:  "LEGACY_COMP",
			computeEnvNames: []string{"COMP_A", "COMP_B"},
			expectedMemory: map[string]string{
				"MEM_A": "gpu-0:50",
				"MEM_B": "gpu-0:50",
			},
			expectedCompute: map[string]string{
				"COMP_A": "gpu-0:25",
				"COMP_B": "gpu-0:25",
			},
		},
		{
			name:            "empty lists fall back to legacy single env names",
			memoryEnvName:   "LEGACY_MEM",
			memoryEnvNames:  nil,
			computeEnvName:  "LEGACY_COMP",
			computeEnvNames: nil,
			expectedMemory: map[string]string{
				"LEGACY_MEM": "gpu-0:50",
			},
			expectedCompute: map[string]string{
				"LEGACY_COMP": "gpu-0:25",
			},
		},
		{
			name:            "memory uses list; compute falls back to legacy",
			memoryEnvName:   "LEGACY_MEM",
			memoryEnvNames:  []string{"MEM_A"},
			computeEnvName:  "LEGACY_COMP",
			computeEnvNames: nil,
			expectedMemory: map[string]string{
				"MEM_A": "gpu-0:50",
			},
			expectedCompute: map[string]string{
				"LEGACY_COMP": "gpu-0:25",
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			basePlugin := makeTestBasePlugin(t)
			basePlugin.Conf.VirtualGPUMemoryWeightEnvName = tt.memoryEnvName
			basePlugin.Conf.VirtualGPUMemoryWeightEnvNames = tt.memoryEnvNames
			basePlugin.Conf.VirtualGPUComputeWeightEnvName = tt.computeEnvName
			basePlugin.Conf.VirtualGPUComputeWeightEnvNames = tt.computeEnvNames

			resourcePlugin := NewVirtualGPUPlugin(basePlugin)
			plugin, ok := resourcePlugin.(*VirtualGPUPlugin)
			if !assert.True(t, ok) {
				return
			}

			memoryEnvs := map[string]string{}
			plugin.injectGPUMemoryEnvVariables(memoryEnvs, []string{"gpu-0"}, 5)
			assert.Equal(t, tt.expectedMemory, memoryEnvs)

			computeEnvs := map[string]string{}
			plugin.injectMilliGPUEnvVariables(computeEnvs, []string{"gpu-0"}, 250, "test-pod-uid")
			assert.Equal(t, tt.expectedCompute, computeEnvs)
		})
	}
}
