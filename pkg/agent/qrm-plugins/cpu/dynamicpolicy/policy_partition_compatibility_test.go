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
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	cpuconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/consts"
	advisorapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/cpuadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm/statedirectory"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/timemonitor"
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

func TestRemovePodRecoversEmptyDefaultShareWithRemainingOwners(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		missing := missing
		name := "empty"
		if missing {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testRemovePodRecoversDefaultShare(t, missing, false)
		})
	}
}

func TestResidualCleanupRecoversEmptyDefaultShareWithRemainingOwners(t *testing.T) {
	t.Parallel()
	testRemovePodRecoversDefaultShare(t, false, true)
}

func testRemovePodRecoversDefaultShare(t *testing.T, missing, residualCleanup bool) {
	t.Helper()
	topology, err := machine.GenerateDummyCPUTopology(16, 2, 4)
	require.NoError(t, err)
	dir := t.TempDir()
	p, err := getTestDynamicPolicyWithoutInitialization(topology, dir)
	require.NoError(t, err)
	p.config.dynamicConfig.GetDynamicConfiguration().EnableReclaim = true
	p.config.dynamicConfig.GetDynamicConfiguration().FillDefaultSharePoolWithNonReclaimCPUs = false
	p.config.enableCPUAdvisor = true
	p.advisor.advisorClient = &advisorPoolTestClient{}
	p.advisor.advisorMonitor, err = timemonitor.NewTimeMonitor("advisor", time.Second, time.Minute, time.Minute, "unhealthy", &metrics.DummyMetrics{}, 1, true)
	require.NoError(t, err)
	pool := func(name string, cpus machine.CPUSet) *state.AllocationInfo {
		assignments, err := machine.GetNumaAwareAssignments(topology, cpus)
		require.NoError(t, err)
		return &state.AllocationInfo{AllocationMeta: commonstate.GenerateGenericPoolAllocationMeta(name), AllocationResult: cpus.Clone(), OriginalAllocationResult: cpus.Clone(), TopologyAwareAssignments: assignments, OriginalTopologyAwareAssignments: machine.DeepcopyCPUAssignment(assignments)}
	}
	reclaim := topology.CPUDetails.CPUsInNUMANodes(1).Difference(p.config.reservedCPUs)
	bound := topology.CPUDetails.CPUsInNUMANodes(0).Difference(p.config.reservedCPUs)
	entries := state.PodEntries{
		commonstate.PoolNameReserve: {"": pool(commonstate.PoolNameReserve, p.config.reservedCPUs)},
		commonstate.PoolNameReclaim: {"": pool(commonstate.PoolNameReclaim, reclaim)},
		commonstate.PoolNameShare:   {"": pool(commonstate.PoolNameShare, machine.NewCPUSet())},
		"share-NUMA0":               {"": pool("share-NUMA0", bound)},
	}
	if missing {
		delete(entries, commonstate.PoolNameShare)
	}
	entries["share-NUMA0"][""].QoSLevel = apiconsts.PodAnnotationQoSLevelSharedCores
	entries["share-NUMA0"][""].Annotations = map[string]string{"numa_binding": "true"}
	for _, uid := range []string{"retired", "remaining"} {
		entries[uid] = state.ContainerEntries{"main": {AllocationMeta: commonstate.AllocationMeta{PodUid: uid, PodName: uid, ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), OwnerPoolName: commonstate.PoolNameShare, QoSLevel: apiconsts.PodAnnotationQoSLevelSharedCores, Annotations: map[string]string{apiconsts.PodAnnotationAggregatedRequestsKey: "{\"cpu\":\"1\"}"}}, RequestQuantity: 1, AllocationResult: machine.NewCPUSet(), OriginalAllocationResult: machine.NewCPUSet()}}
	}
	entries["bound"] = state.ContainerEntries{"main": {AllocationMeta: commonstate.AllocationMeta{PodUid: "bound", PodName: "bound", ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), OwnerPoolName: "share-NUMA0", QoSLevel: apiconsts.PodAnnotationQoSLevelSharedCores, Annotations: map[string]string{"numa_binding": "true", "numa_hint": "0", apiconsts.PodAnnotationAggregatedRequestsKey: "{\"cpu\":\"1\"}"}}, RequestQuantity: 1, AllocationResult: bound.Clone(), OriginalAllocationResult: bound.Clone(), TopologyAwareAssignments: map[int]machine.CPUSet{0: bound.Clone()}, OriginalTopologyAwareAssignments: map[int]machine.CPUSet{0: bound.Clone()}}}
	machineState, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: machineState}, state.CommitOptions{Persist: true}))
	before := p.state.GetRevision()
	if residualCleanup {
		p.residualHitMap = map[string]int64{"retired": int64(maxResidualTime / stateCheckPeriod)}
		err = p.clearResidualStateAfterPodList(context.Background(), []*v1.Pod{
			{ObjectMeta: metav1.ObjectMeta{UID: types.UID("remaining")}},
			{ObjectMeta: metav1.ObjectMeta{UID: types.UID("bound")}},
		})
	} else {
		_, err = p.RemovePod(context.Background(), &pluginapi.RemovePodRequest{PodUid: "retired"})
	}
	require.NoError(t, err)
	require.Equal(t, before+1, p.state.GetRevision())
	committed := p.state.GetPodEntries()
	require.NotContains(t, committed, "retired")
	require.Contains(t, committed, "remaining")
	share := committed[commonstate.PoolNameShare][""].AllocationResult
	require.False(t, share.IsEmpty())
	require.True(t, share.Intersection(reclaim).IsEmpty())
	require.True(t, share.Intersection(bound).IsEmpty())
	require.True(t, committed["remaining"]["main"].AllocationResult.Equals(share))
	restarted, err := state.NewCheckpointState(&statedirectory.StateDirectoryConfiguration{StateFileDirectory: dir}, cpuPluginStateFileName, cpuconsts.CPUResourcePluginPolicyNameDynamic, topology, false, state.GenerateMachineStateFromPodEntries, metrics.DummyMetrics{})
	require.NoError(t, err)
	require.Equal(t, committed, restarted.GetPodEntries())
	require.Equal(t, before+1, restarted.GetRevision())
	request, _, err := p.createGetAdviceRequestAtRevision()
	require.NoError(t, err)
	require.NotContains(t, request.Entries, "retired", "the next Advisor frame must retire the removed metadata")
	require.Contains(t, request.Entries, "remaining")
	_, err = p.RemovePod(context.Background(), &pluginapi.RemovePodRequest{PodUid: "retired"})
	require.NoError(t, err)
	require.Equal(t, before+1, p.state.GetRevision(), "repeated retirement must not publish another revision")
}

func TestDefaultShareRecoveryIgnoresMetadataOnlyZeroCPUContainers(t *testing.T) {
	t.Parallel()
	entries := state.PodEntries{"zero": {"main": {
		AllocationMeta: commonstate.AllocationMeta{
			PodUid: "zero", ContainerName: "main", OwnerPoolName: commonstate.PoolNameShare,
			QoSLevel:    apiconsts.PodAnnotationQoSLevelSharedCores,
			Annotations: map[string]string{apiconsts.PodAnnotationAggregatedRequestsKey: "{\"cpu\":\"0\"}"},
		},
		AllocationResult: machine.NewCPUSet(), OriginalAllocationResult: machine.NewCPUSet(),
	}}}
	require.False(t, hasLiveDefaultShareOwner(entries))
	entries["zero"]["main"].RequestQuantity = 1
	require.True(t, hasLiveDefaultShareOwner(entries), "a positive persisted request retains ownership even when its old cpuset is empty")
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

func TestRemovePodRecoveryRejectsEmptyResidualWithoutPublishingDeletion(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)
	p.config.dynamicConfig.GetDynamicConfiguration().EnableReclaim = true
	p.config.enableCPUAdvisor = true
	p.advisor.advisorClient = &advisorPoolTestClient{}
	p.advisor.advisorMonitor, err = timemonitor.NewTimeMonitor("advisor", time.Second, time.Minute, time.Minute, "unhealthy", &metrics.DummyMetrics{}, 1, true)
	require.NoError(t, err)
	all := topology.CPUDetails.CPUs().Difference(p.config.reservedCPUs)
	assignments, err := machine.GetNumaAwareAssignments(topology, all)
	require.NoError(t, err)
	entries := state.PodEntries{
		commonstate.PoolNameReclaim: {"": {AllocationMeta: commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim), AllocationResult: all.Clone(), OriginalAllocationResult: all.Clone(), TopologyAwareAssignments: assignments, OriginalTopologyAwareAssignments: machine.DeepcopyCPUAssignment(assignments)}},
		commonstate.PoolNameShare:   {"": {AllocationMeta: commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameShare), AllocationResult: machine.NewCPUSet(), OriginalAllocationResult: machine.NewCPUSet()}},
	}
	for _, uid := range []string{"retired", "remaining"} {
		entries[uid] = state.ContainerEntries{"main": {AllocationMeta: commonstate.AllocationMeta{PodUid: uid, ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), OwnerPoolName: commonstate.PoolNameShare, QoSLevel: apiconsts.PodAnnotationQoSLevelSharedCores, Annotations: map[string]string{apiconsts.PodAnnotationAggregatedRequestsKey: "{\"cpu\":\"1\"}"}}, RequestQuantity: 1, AllocationResult: machine.NewCPUSet(), OriginalAllocationResult: machine.NewCPUSet()}}
	}
	ms, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: ms}, state.CommitOptions{Persist: true}))
	before, revision := p.state.GetPodEntries(), p.state.GetRevision()
	_, err = p.RemovePod(context.Background(), &pluginapi.RemovePodRequest{PodUid: "retired"})
	require.ErrorIs(t, err, ErrDefaultShareResidualEmptyWithOwner)
	require.Equal(t, revision, p.state.GetRevision())
	require.Equal(t, before, p.state.GetPodEntries())
	require.False(t, p.adjustment.cpuSetAdjustmentRetryDirty)
}

func TestAllocationRollbackPreservesSharedOverlapWithoutResidualBackfill(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithInitialization(topology, t.TempDir())
	require.NoError(t, err)
	p.config.reservedCPUs = machine.NewCPUSet()
	conf := p.config.dynamicConfig.GetDynamicConfiguration()
	conf.EnableReclaim = true
	conf.FillDefaultSharePoolWithNonReclaimCPUs = false
	p.config.enableCPUAdvisor = true
	p.advisor.advisorMonitor, err = timemonitor.NewTimeMonitor("advisor", time.Second, time.Minute, time.Minute, "unhealthy", &metrics.DummyMetrics{}, 1, true)
	require.NoError(t, err)
	entries := state.PodEntries{
		commonstate.PoolNameReclaim: {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameReclaim, machine.NewCPUSet(0, 1))},
		commonstate.PoolNameShare:   {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameShare, machine.MustParse("2-7"))},
		"shared": {"main": {AllocationMeta: commonstate.AllocationMeta{
			PodUid: "shared", ContainerName: "main", OwnerPoolName: commonstate.PoolNameShare,
			QoSLevel:    apiconsts.PodAnnotationQoSLevelSharedCores,
			Annotations: map[string]string{apiconsts.PodAnnotationAggregatedRequestsKey: "{\"cpu\":\"1\"}"},
		}, RequestQuantity: 1, AllocationResult: machine.MustParse("2-7"), OriginalAllocationResult: machine.MustParse("2-7")}},
	}
	ms, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: ms, AllowSharedCoresOverlapReclaimedCores: true}, state.CommitOptions{Persist: true}))
	before := p.state.GetRevision()
	candidate := entries.Clone()
	candidate["failed"] = state.ContainerEntries{"main": {
		AllocationMeta: commonstate.AllocationMeta{PodUid: "failed", ContainerName: "main", QoSLevel: apiconsts.PodAnnotationQoSLevelSharedCores},
		RampUp:         true, RequestQuantity: 1, AllocationResult: machine.NewCPUSet(2, 3), OriginalAllocationResult: machine.NewCPUSet(2, 3),
	}}
	candidateMS, err := generateMachineStateFromPodEntries(topology, candidate, ms)
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: candidate, MachineState: candidateMS, AllowSharedCoresOverlapReclaimedCores: true}, state.CommitOptions{Persist: false}))
	err = p.rollbackAllocationState(&pluginapi.ResourceRequest{PodUid: "failed", ContainerName: "main"}, allocationRollbackSnapshot{
		revision: before, podEntries: entries.Clone(), machineState: ms.Clone(), allowOverlap: true,
	})
	require.NoError(t, err)
	require.NotContains(t, p.state.GetPodEntries(), "failed")
	require.False(t, p.state.GetAllocationInfo("shared", "main").AllocationResult.IsEmpty())
	require.Equal(t, before+2, p.state.GetRevision())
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
