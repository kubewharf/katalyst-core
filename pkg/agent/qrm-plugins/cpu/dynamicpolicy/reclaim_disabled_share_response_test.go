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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	advisorapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/cpuadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	cpusetutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/util"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestAdvisorDisabledReclaimWithShareResponsePreservesFrozenAllocation(t *testing.T) {
	t.Parallel()
	p, cleanup := newReclaimReuseTestPolicy(t)
	defer cleanup()
	p.config.dynamicConfig.GetDynamicConfiguration().EnableReclaim = false
	frozen := machine.NewCPUSet(4, 52, 28, 76)
	expectedShare := p.machine.machineInfo.CPUTopology.CPUDetails.CPUs().Difference(p.config.reservedCPUs).Difference(frozen)
	entries := precommitPartitionEntriesWithShare(frozen, machine.NewCPUSet(), machine.NewCPUSet(5, 53, 29, 77))
	machineState, err := generateMachineStateFromPodEntries(p.machine.machineInfo.CPUTopology, entries, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: machineState}, state.CommitOptions{}))
	handlerCalls := 0
	p.adjustment.cpuSetAdjustmentHandlers = map[string]cpusetutil.CPUSetAdjustmentHandler{
		"inspect": func(_ context.Context, _ cpusetutil.CPUSetAdjustmentHandlerCtx) error {
			handlerCalls++
			committed := p.state.GetPodEntries()
			require.True(t, reclaimPoolCPUSet(committed).Equals(frozen))
			share, err := committed.GetCPUSetForPool(commonstate.PoolNameShare)
			require.NoError(t, err)
			require.True(t, share.Intersection(frozen).IsEmpty(), "shared allocation must exclude the frozen reclaim CPUs")
			assert.True(t, share.Equals(expectedShare), "the committed share pool must retain the full frozen residual")
			return nil
		},
	}
	resp := &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
		commonstate.PoolNameShare: {Entries: map[string]*advisorapi.CalculationInfo{
			commonstate.FakedContainerName: {
				OwnerPoolName: commonstate.PoolNameShare,
				CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
					-1: {Blocks: []*advisorapi.Block{{BlockId: "shared-response", Result: 4}}},
				},
			},
		}},
		"dedicated-pod": {Entries: map[string]*advisorapi.CalculationInfo{
			"main": {OwnerPoolName: commonstate.PoolNameDedicated},
		}},
	}}
	require.NoError(t, p.allocateByCPUAdvisor(nil, resp, nil))
	require.Equal(t, 1, handlerCalls)
	committed := p.state.GetPodEntries()
	require.True(t, reclaimPoolCPUSet(committed).Equals(frozen))
	share, err := committed.GetCPUSetForPool(commonstate.PoolNameShare)
	require.NoError(t, err)
	require.False(t, share.IsEmpty())
	require.True(t, share.Intersection(frozen).IsEmpty())
	require.True(t, share.Equals(expectedShare))
}
