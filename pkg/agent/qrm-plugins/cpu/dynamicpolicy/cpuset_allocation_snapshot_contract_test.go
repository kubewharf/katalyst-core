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

package dynamicpolicy

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

type allocationSnapshotOnlyReader struct {
	state.ReadonlyState
	t          *testing.T
	allocation state.AllocationStateSnapshot
	reads      int
}

func (s *allocationSnapshotOnlyReader) GetAllocationStateSnapshot() (state.AllocationStateSnapshot, uint64) {
	s.reads++
	return s.allocation, 37
}

func (s *allocationSnapshotOnlyReader) GetAdvisorStateSnapshot() (state.PodEntries, state.NUMANodeMap, uint64) {
	s.t.Fatal("allocation and overlap flags must come from the same snapshot")
	return nil, nil, 0
}

func (s *allocationSnapshotOnlyReader) GetAllowSharedCoresOverlapReclaimedCores() bool {
	s.t.Fatal("separate overlap getter mixes allocation generations")
	return false
}

func (s *allocationSnapshotOnlyReader) GetDisableDedicatedCoresOverlapReclaimedCores() bool {
	s.t.Fatal("separate dedicated overlap getter mixes allocation generations")
	return false
}

func TestAdjustmentSnapshotReadsOneAllocationGeneration(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(2, 1, 1)
	require.NoError(t, err)
	cache := state.NewCPUPluginState(topology)
	source := &allocationSnapshotOnlyReader{
		ReadonlyState: cache, t: t,
		allocation: state.AllocationStateSnapshot{
			PodEntries:                            state.PodEntries{"pod": {"main": &state.AllocationInfo{AllocationResult: machine.NewCPUSet(1)}}},
			MachineState:                          state.NUMANodeMap{0: &state.NUMANodeState{AllocatedCPUSet: machine.NewCPUSet(1)}},
			AllowSharedCoresOverlapReclaimedCores: true,
			DisableDedicatedCoresOverlapReclaimedCores: true,
		},
	}
	snapshot := newCPUSetAdjustmentStateSnapshot(source)
	require.Equal(t, 1, source.reads)
	allocation, revision := snapshot.GetAllocationStateSnapshot()
	require.Equal(t, uint64(37), revision)
	require.Equal(t, source.allocation.PodEntries.Clone(), allocation.PodEntries)
	require.Equal(t, source.allocation.MachineState.Clone(), allocation.MachineState)
	require.True(t, allocation.AllowSharedCoresOverlapReclaimedCores)
	require.True(t, allocation.DisableDedicatedCoresOverlapReclaimedCores)
}
