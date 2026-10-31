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

package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestAllocationSnapshotIncludesFlagsAndOwnsCopies(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(2, 1, 1)
	require.NoError(t, err)
	for _, checkpoint := range []bool{false, true} {
		checkpoint := checkpoint
		t.Run(fmt.Sprint(checkpoint), func(t *testing.T) {
			t.Parallel()
			cache := NewCPUPluginState(topology)
			require.NoError(t, cache.SetPodEntries(PodEntries{"pod": {"main": &AllocationInfo{AllocationResult: machine.NewCPUSet(1)}}}))
			require.NoError(t, cache.SetMachineState(NUMANodeMap{0: &NUMANodeState{AllocatedCPUSet: machine.NewCPUSet(1)}}))
			require.NoError(t, cache.SetAllowSharedCoresOverlapReclaimedCores(true))
			require.NoError(t, cache.SetDisableDedicatedCoresOverlapReclaimedCores(true))
			var s ReadonlyState = cache
			if checkpoint {
				s = &stateCheckpoint{cache: cache}
			}
			expected := AllocationStateSnapshot{
				PodEntries: cache.GetPodEntries(), MachineState: cache.GetMachineState(),
				AllowSharedCoresOverlapReclaimedCores:      true,
				DisableDedicatedCoresOverlapReclaimedCores: true,
			}
			snapshot, revision := s.GetAllocationStateSnapshot()
			require.Equal(t, cache.GetRevision(), revision)
			require.Equal(t, expected, snapshot)
			snapshot.PodEntries["pod"]["main"].AllocationResult = machine.NewCPUSet(0)
			snapshot.MachineState[0].AllocatedCPUSet = machine.NewCPUSet(0)
			fresh, _ := s.GetAllocationStateSnapshot()
			require.Equal(t, expected, fresh)
		})
	}
}

func TestAllocationSnapshotConcurrentGenerationKeepsFlags(t *testing.T) {
	t.Parallel()
	topology, err := machine.GenerateDummyCPUTopology(2, 1, 1)
	require.NoError(t, err)
	s := NewCPUPluginState(topology)
	publish := func(id int) {
		s.Lock()
		defer s.Unlock()
		s.podEntries = PodEntries{fmt.Sprint(id): {}}
		s.machineState = NUMANodeMap{0: &NUMANodeState{AllocatedCPUSet: machine.NewCPUSet(id)}}
		s.allowSharedCoresOverlapReclaimedCores = id == 1
		s.disableDedicatedCoresOverlapReclaimedCores = id == 0
		s.revision++
	}
	publish(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			publish(i % 2)
		}
	}()
	for i := 0; i < 1000; i++ {
		snapshot, _ := s.GetAllocationStateSnapshot()
		id := 0
		if snapshot.AllowSharedCoresOverlapReclaimedCores {
			id = 1
		}
		assert.Contains(t, snapshot.PodEntries, fmt.Sprint(id))
		assert.True(t, snapshot.MachineState[0].AllocatedCPUSet.Equals(machine.NewCPUSet(id)))
		assert.Equal(t, id == 0, snapshot.DisableDedicatedCoresOverlapReclaimedCores)
	}
	<-done
}
