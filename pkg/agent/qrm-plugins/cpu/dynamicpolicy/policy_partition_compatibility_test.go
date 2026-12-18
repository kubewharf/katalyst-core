/*
Copyright 2026 The Katalyst Authors.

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

package dynamicpolicy

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	advisorapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/cpuadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestAdvisorPreservesLegacyDedicatedReclaimOverlapWithoutPhysicalPartition(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(96, 2, 4)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)
	dynamicConf := p.config.dynamicConfig.GetDynamicConfiguration()
	dynamicConf.EnableReclaim = true
	dynamicConf.BulkheadConfig.Enable = true
	dynamicConf.BulkheadConfig.EnableBulkheadCpusetTopology = false
	dynamicConf.EnableRampUpReclaimHardPartition = false
	all := topology.CPUDetails.CPUs().Difference(p.config.reservedCPUs)
	pool := func(name string, cpus machine.CPUSet) *state.AllocationInfo {
		assignments, err := machine.GetNumaAwareAssignments(topology, cpus)
		require.NoError(t, err)
		return &state.AllocationInfo{
			AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(name),
			AllocationResult: cpus.Clone(), OriginalAllocationResult: cpus.Clone(),
			TopologyAwareAssignments: assignments, OriginalTopologyAwareAssignments: machine.DeepcopyCPUAssignment(assignments),
		}
	}
	dedicated := pool("dedicated", all)
	dedicated.PodUid, dedicated.PodName, dedicated.ContainerName = "dedicated-pod", "dedicated-pod", "main"
	dedicated.ContainerType = pluginapi.ContainerType_MAIN.String()
	dedicated.QoSLevel = apiconsts.PodAnnotationQoSLevelDedicatedCores
	dedicated.Annotations = map[string]string{"numa_binding": "true", "numa_exclusive": "true"}
	dedicated.RequestQuantity = 90
	entries := state.PodEntries{
		"dedicated-pod":             {"main": dedicated},
		commonstate.PoolNameReserve: {"": pool(commonstate.PoolNameReserve, p.config.reservedCPUs)},
		commonstate.PoolNameReclaim: {"": pool(commonstate.PoolNameReclaim, all)},
	}
	machineState, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: machineState}, state.CommitOptions{Persist: true}))
	before := p.state.GetRevision()
	resp := &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{}}
	blocks := advisorapi.BlockCPUSet{}
	reclaim := machine.NewCPUSet()
	for _, name := range []string{"dedicated-pod", commonstate.PoolNameReclaim, commonstate.PoolNameReserve} {
		container := ""
		owner := name
		if name == "dedicated-pod" {
			container, owner = "main", commonstate.PoolNameDedicated
		}
		info := &advisorapi.CalculationInfo{OwnerPoolName: owner, CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{}}
		for numa, cpus := range entries[name][container].TopologyAwareAssignments {
			if name == commonstate.PoolNameReclaim {
				cpus = takeFirstNCPUSet(cpus, 13)
				reclaim = reclaim.Union(cpus)
			}
			id := name + "/" + machine.NewCPUSet(numa).String()
			blocks[id] = cpus
			info.CalculationResultsByNumas[int64(numa)] = &advisorapi.NumaCalculationResult{Blocks: []*advisorapi.Block{{BlockId: id, Result: uint64(cpus.Size())}}}
		}
		resp.Entries[name] = &advisorapi.CalculationEntries{Entries: map[string]*advisorapi.CalculationInfo{container: info}}
	}
	require.NoError(t, prepareAndCommitAdvisorBlocks(p, blocks, resp, false))
	require.Equal(t, before+1, p.state.GetRevision())
	require.True(t, p.state.GetAllocationInfo(commonstate.PoolNameReclaim, "").AllocationResult.Equals(reclaim))
	require.True(t, p.state.GetAllocationInfo("dedicated-pod", "main").AllocationResult.Equals(all))
	for _, numa := range topology.CPUDetails.NUMANodes().ToSliceInt() {
		require.NotEmpty(t, p.state.GetAllocationInfo(commonstate.PoolNameReclaim, "").TopologyAwareAssignments[numa].ToSliceInt())
	}
}

func TestAdvisorOverrideRespectsDedicatedOverlapAndTopologyModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                 string
		bulkhead, topology, disableDedicated bool
	}{
		{name: "logical", bulkhead: true},
		{name: "bulkhead disabled", topology: true},
		{name: "physical", bulkhead: true, topology: true},
		{name: "dedicated disjoint", bulkhead: true, disableDedicated: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topology, err := machine.GenerateDummyCPUTopology(16, 1, 1)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
			require.NoError(t, err)
			p.config.reservedCPUs = machine.NewCPUSet()
			conf := p.config.dynamicConfig.GetDynamicConfiguration()
			conf.EnableReclaim = true
			conf.BulkheadConfig.Enable = tc.bulkhead
			conf.BulkheadConfig.EnableBulkheadCpusetTopology = tc.topology
			raw := machine.NewCPUSet(0, 1, 2, 8, 9, 10)
			entries := state.PodEntries{
				commonstate.PoolNameReclaim: {"": {AllocationMeta: commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim), AllocationResult: raw.Clone()}},
				commonstate.PoolNameShare:   {"": {AllocationMeta: commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameShare), AllocationResult: machine.NewCPUSet(2, 10)}},
				"dedicated":                 {"main": {AllocationMeta: commonstate.AllocationMeta{PodUid: "dedicated", ContainerName: "main", OwnerPoolName: commonstate.PoolNameDedicated, QoSLevel: apiconsts.PodAnnotationQoSLevelDedicatedCores}, AllocationResult: machine.NewCPUSet(0, 8)}},
			}
			before, err := json.Marshal(entries)
			require.NoError(t, err)
			override, err := p.buildAdjustmentCommitOverrideFromPodEntriesWithDynamicConfig(entries, false, tc.disableDedicated, conf)
			require.NoError(t, err)
			require.NotNil(t, override)
			want := machine.NewCPUSet(0, 1, 8, 9)
			if tc.disableDedicated || (tc.bulkhead && tc.topology) {
				want = machine.NewCPUSet(1, 9)
			}
			require.True(t, want.Equals(override.ReclaimEffective), "got=%s want=%s", override.ReclaimEffective, want)
			require.True(t, override.ReclaimEffective.IsSubsetOf(raw))
			after, err := json.Marshal(entries)
			require.NoError(t, err)
			require.Equal(t, before, after, "override construction must not mutate the candidate")
		})
	}
}

func TestAdvisorSoftDedicatedOverlapPreservesActiveSNBProtection(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(16, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)
	p.config.reservedCPUs = machine.NewCPUSet()
	conf := p.config.dynamicConfig.GetDynamicConfiguration()
	conf.EnableReclaim = true
	conf.BulkheadConfig.Enable = true
	conf.BulkheadConfig.EnableBulkheadCpusetTopology = false
	p.config.enableCPUAdvisor = true
	entries := state.PodEntries{
		commonstate.PoolNameReclaim: {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameReclaim, machine.NewCPUSet(0, 1, 8, 9))},
		"dedicated": {"main": {
			AllocationMeta:  commonstate.AllocationMeta{PodUid: "dedicated", ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), OwnerPoolName: commonstate.PoolNameDedicated, QoSLevel: apiconsts.PodAnnotationQoSLevelDedicatedCores},
			RequestQuantity: 1, AllocationResult: machine.NewCPUSet(0, 8), OriginalAllocationResult: machine.NewCPUSet(0, 8),
		}},
		"snb": {"main": {
			AllocationMeta:  commonstate.AllocationMeta{PodUid: "snb", ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), QoSLevel: apiconsts.PodAnnotationQoSLevelSharedCores, Annotations: map[string]string{"numa_binding": "true", "numa_hint": "0"}},
			RequestQuantity: 1, RampUp: true, AllocationResult: machine.NewCPUSet(0, 8), OriginalAllocationResult: machine.NewCPUSet(0, 8),
		}},
	}
	ms, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: ms}, state.CommitOptions{Persist: true}))
	resp := &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
		commonstate.PoolNameReclaim: {Entries: map[string]*advisorapi.CalculationInfo{"": {OwnerPoolName: commonstate.PoolNameReclaim, CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{0: {Blocks: []*advisorapi.Block{{BlockId: "reclaim", Result: 4}}}}}}},
		"dedicated":                 {Entries: map[string]*advisorapi.CalculationInfo{"main": {OwnerPoolName: commonstate.PoolNameDedicated, CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{0: {Blocks: []*advisorapi.Block{{BlockId: "dedicated", Result: 2}}}}}}},
	}}
	require.NoError(t, prepareAndCommitAdvisorBlocks(p, advisorapi.BlockCPUSet{"reclaim": machine.NewCPUSet(0, 1, 8, 9), "dedicated": machine.NewCPUSet(0, 8)}, resp, false))
	reclaim := p.state.GetAllocationInfo(commonstate.PoolNameReclaim, "").AllocationResult
	require.True(t, reclaim.Equals(machine.NewCPUSet(1, 9)))
	require.True(t, reclaim.Intersection(p.state.GetAllocationInfo("snb", "main").AllocationResult).IsEmpty())
}

func compatibilityPoolEntry(t *testing.T, topology *machine.CPUTopology, name string, cpus machine.CPUSet) *state.AllocationInfo {
	t.Helper()
	assignments, err := machine.GetNumaAwareAssignments(topology, cpus)
	require.NoError(t, err)
	return &state.AllocationInfo{
		AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(name),
		AllocationResult: cpus.Clone(), OriginalAllocationResult: cpus.Clone(),
		TopologyAwareAssignments: assignments, OriginalTopologyAwareAssignments: machine.DeepcopyCPUAssignment(assignments),
	}
}
