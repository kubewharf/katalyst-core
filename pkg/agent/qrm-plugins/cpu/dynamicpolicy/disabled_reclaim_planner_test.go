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
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/advisorsvc"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	advisorapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/cpuadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation/finders/feature_cpu"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestDefaultShareMaterializationModeFor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		frozen frozenReclaimPlacementConstraint
		resp   *advisorapi.ListAndWatchResponse
		want   defaultShareMaterializationMode
	}{
		{
			name: "disabled reclaim disjoint frozen placement uses local residual",
			frozen: frozenReclaimPlacementConstraint{
				cpus: machine.NewCPUSet(2, 6),
			},
			resp: &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
				commonstate.PoolNameShare: {},
			}},
			want: defaultShareMaterializationFrozenResidual,
		},
		{
			name: "overlap allowed keeps exact planning",
			frozen: frozenReclaimPlacementConstraint{
				cpus: machine.NewCPUSet(2, 6), allowSharedOverlap: true,
			},
			resp: &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
				commonstate.PoolNameShare: {},
			}},
			want: defaultShareMaterializationDisabled,
		},
		{
			name: "active reclaim has no frozen placement",
			frozen: frozenReclaimPlacementConstraint{
				cpus: machine.NewCPUSet(),
			},
			resp: &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
				commonstate.PoolNameShare: {},
			}},
			want: defaultShareMaterializationDisabled,
		},
		{
			name: "missing default share keeps existing zero-share contract",
			frozen: frozenReclaimPlacementConstraint{
				cpus: machine.NewCPUSet(2, 6),
			},
			resp: &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{}},
			want: defaultShareMaterializationDisabled,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, defaultShareMaterializationModeFor(nil, tc.frozen, tc.resp))
		})
	}
}

func TestDefaultShareMaterializationModeForExplicitBackfill(t *testing.T) {
	t.Parallel()

	topology, err := machine.GenerateDummyCPUTopology(4, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)
	conf := p.config.dynamicConfig.GetDynamicConfiguration()
	conf.FillDefaultSharePoolWithNonReclaimCPUs = true
	require.Equal(t, defaultShareMaterializationNormal,
		defaultShareMaterializationModeFor(conf, frozenReclaimPlacementConstraint{}, nil))
}

func TestFrozenReclaimConstraintToDisjointDescriptors(t *testing.T) {
	t.Parallel()

	frozen := machine.NewCPUSet(0, 4)
	all := machine.NewCPUSet(0, 1, 2, 3, 4, 5, 6, 7)
	entries := state.PodEntries{
		"steady-share": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
			PodUid: "steady-share", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
		}}},
		"ramp-share": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
			PodUid: "ramp-share", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
		}, RampUp: true}},
		"ramp-isolation": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
			PodUid: "ramp-isolation", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
			OwnerPoolName: commonstate.PoolNamePrefixIsolation + "-ramp",
		}, RampUp: true}},
	}

	tests := []struct {
		name             string
		descriptor       advisorBlockDescriptor
		allowShared      bool
		disableDedicated bool
		want             machine.CPUSet
	}{
		{
			name: "steady ordinary share is disjoint when AO is disabled",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassShared, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameShare, "steady-share", "main", "")},
			},
			want: all.Difference(frozen),
		},
		{
			name: "isolation is disjoint when AO is disabled",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassShared, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNamePrefixIsolation+"-pod", "steady-share", "main", "")},
			},
			want: all.Difference(frozen),
		},
		{
			name: "dedicated overlap remains legal",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassDedicated, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameDedicated, "dedicated", "main", "")},
			},
			want: all,
		},
		{
			name: "dedicated is disjoint when configured",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassDedicated, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameDedicated, "dedicated", "main", "")},
			},
			disableDedicated: true,
			want:             all.Difference(frozen),
		},
		{
			name: "ordinary share overlap remains legal when AO is enabled",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassShared, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameShare, "steady-share", "main", "")},
			},
			allowShared: true,
			want:        all,
		},
		{
			name: "ramp-up shared keeps existing non-HP semantics",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassShared, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameShare, "ramp-share", "main", "")},
			},
			want: all,
		},
		{
			name: "pool-style ramp-up isolation keeps existing non-HP semantics",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassShared, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(
					commonstate.PoolNamePrefixIsolation+"-ramp",
					commonstate.PoolNamePrefixIsolation+"-ramp", "", "")},
			},
			want: all,
		},
		{
			name: "reclaim descriptor is fixed to frozen identity",
			descriptor: advisorBlockDescriptor{
				Class: advisorBlockClassMandatoryReclaim, Eligible: all,
				Owners: []string{canonicalAdvisorBlockOwner(commonstate.PoolNameReclaim, commonstate.PoolNameReclaim, commonstate.FakedContainerName, "")},
			},
			want: frozen,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			constraint := frozenReclaimPlacementConstraint{
				entries: entries, cpus: frozen,
				allowSharedOverlap: tc.allowShared, disableDedicatedOverlap: tc.disableDedicated,
			}
			got, err := applyFrozenReclaimConstraintToDisjointDescriptors(
				[]advisorBlockDescriptor{tc.descriptor}, constraint)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.True(t, got[0].Eligible.Equals(tc.want), "eligible=%s want=%s", got[0].Eligible, tc.want)
		})
	}
}

func TestFrozenReclaimAdvisorAttemptAvoidsDisallowedOwners(t *testing.T) {
	t.Parallel()

	for _, disjoint := range []bool{false, true} {
		disjoint := disjoint
		t.Run(map[bool]string{false: "legacy", true: "disjoint"}[disjoint], func(t *testing.T) {
			t.Parallel()
			topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
			require.NoError(t, err)
			dynamicConf := p.config.dynamicConfig.GetDynamicConfiguration()
			dynamicConf.EnableReclaim = false

			frozen := machine.NewCPUSet(0, 4)
			entries := state.PodEntries{
				commonstate.PoolNameReclaim: {
					commonstate.FakedContainerName: &state.AllocationInfo{
						AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
						AllocationResult: frozen,
					},
				},
				"pod": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
					PodUid: "pod", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
					OwnerPoolName: commonstate.PoolNamePrefixIsolation + "-pod",
				}}},
			}
			p.state.SetPodEntries(entries, false)

			resp := &advisorapi.ListAndWatchResponse{
				DisableDedicatedCoresOverlapReclaimedCores: disjoint,
				Entries: map[string]*advisorapi.CalculationEntries{
					commonstate.PoolNameShare: {Entries: map[string]*advisorapi.CalculationInfo{
						commonstate.FakedContainerName: {
							OwnerPoolName: commonstate.PoolNameShare,
							CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
								commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "share", Result: 3}}},
							},
						},
					}},
					"pod": {Entries: map[string]*advisorapi.CalculationInfo{
						"main": {
							OwnerPoolName: commonstate.PoolNamePrefixIsolation + "-pod",
							CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
								commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "isolation", Result: 1}}},
							},
						},
					}},
					commonstate.PoolNameReclaim: {Entries: map[string]*advisorapi.CalculationInfo{
						commonstate.FakedContainerName: {
							OwnerPoolName: commonstate.PoolNameReclaim,
							CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
								commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "reclaim", Result: 2}}},
							},
						},
					}},
				},
			}
			featureGates := map[string]*advisorsvc.FeatureGate{}
			if disjoint {
				featureGates[feature_cpu.NegotiationFeatureGateDedicatedReclaimDisjointPartition] = &advisorsvc.FeatureGate{
					Name: feature_cpu.NegotiationFeatureGateDedicatedReclaimDisjointPartition,
				}
			}
			constraint := newFrozenReclaimPlacementConstraint(
				entries, dynamicConf, false, disjoint)

			planned, _, err := p.generateBlockCPUSetWithCheckpointTransitionForAttempt(
				resp, featureGates, sets.NewInt(), dynamicConf, constraint, true)
			require.NoError(t, err)
			require.True(t, planned["share"].Intersection(frozen).IsEmpty(), "share=%s", planned["share"])
			require.True(t, planned["isolation"].Intersection(frozen).IsEmpty(), "isolation=%s", planned["isolation"])
		})
	}
}

func TestFrozenReclaimDefaultShareIgnoresLegacyQuantity(t *testing.T) {
	t.Parallel()

	for _, disjoint := range []bool{false, true} {
		disjoint := disjoint
		t.Run(map[bool]string{false: "legacy", true: "disjoint"}[disjoint], func(t *testing.T) {
			t.Parallel()
			topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
			require.NoError(t, err)
			dynamicConf := p.config.dynamicConfig.GetDynamicConfiguration()
			dynamicConf.EnableReclaim = false
			dynamicConf.FillDefaultSharePoolWithNonReclaimCPUs = false

			frozen := machine.NewCPUSet(2, 6)
			entries := state.PodEntries{
				commonstate.PoolNameReclaim: {
					commonstate.FakedContainerName: &state.AllocationInfo{
						AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
						AllocationResult: frozen,
					},
				},
			}
			p.state.SetPodEntries(entries, false)

			resp := &advisorapi.ListAndWatchResponse{
				DisableDedicatedCoresOverlapReclaimedCores: disjoint,
				Entries: map[string]*advisorapi.CalculationEntries{
					commonstate.PoolNameShare: {Entries: map[string]*advisorapi.CalculationInfo{
						commonstate.FakedContainerName: {
							OwnerPoolName: commonstate.PoolNameShare,
							CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
								commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "share", Result: 5}}},
							},
						},
					}},
					commonstate.PoolNameReclaim: {Entries: map[string]*advisorapi.CalculationInfo{
						commonstate.FakedContainerName: {
							OwnerPoolName: commonstate.PoolNameReclaim,
							CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
								commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "reclaim", Result: 2}}},
							},
						},
					}},
				},
			}
			featureGates := map[string]*advisorsvc.FeatureGate{}
			if disjoint {
				featureGates[feature_cpu.NegotiationFeatureGateDedicatedReclaimDisjointPartition] = &advisorsvc.FeatureGate{
					Name: feature_cpu.NegotiationFeatureGateDedicatedReclaimDisjointPartition,
				}
			}
			constraint := newFrozenReclaimPlacementConstraint(
				entries, dynamicConf, false, disjoint)

			planned, _, err := p.generateBlockCPUSetWithCheckpointTransitionForAttempt(
				resp, featureGates, sets.NewInt(), dynamicConf, constraint, true)
			require.NoError(t, err)
			require.NotContains(t, planned, "share")
			require.True(t, planned["reclaim"].Equals(frozen), "reclaim=%s", planned["reclaim"])

			pending, err := p.applyBlocksWithDefaultShareMode(
				planned, resp, false, false, dynamicConf, defaultShareMaterializationFrozenResidual)
			require.NoError(t, err)
			share := pending.entries[commonstate.PoolNameShare][commonstate.FakedContainerName].AllocationResult
			reclaim := pending.entries[commonstate.PoolNameReclaim][commonstate.FakedContainerName].AllocationResult
			wantShare := topology.CPUDetails.CPUs().
				Difference(p.config.reservedCPUs).
				Difference(frozen)
			require.True(t, share.Equals(wantShare), "share=%s want=%s", share, wantShare)
			require.True(t, reclaim.Equals(frozen), "reclaim=%s want=%s", reclaim, frozen)
			require.True(t, share.Intersection(reclaim).IsEmpty())

			machineState, err := generateMachineStateFromPodEntries(
				topology, pending.entries, p.state.GetMachineState())
			require.NoError(t, err)
			require.NoError(t, p.validateAdvisorPartitionBeforeCommitWithDynamicConfig(
				pending.entries, machineState, false, disjoint, dynamicConf))
			require.True(t, pending.validateDefaultShareResidual)
			prepared, err := p.preparePendingCPUPartition(pendingCPUPartition{
				expectedRevision:             pending.preCommitRevision,
				entries:                      pending.entries,
				allowOverlap:                 pending.allowOverlap,
				disableDedicated:             pending.disableDedicated,
				source:                       "test",
				residualFloor:                pending.residualFloor,
				dynamicConfig:                pending.dynamicConfig,
				validateDefaultShareResidual: pending.validateDefaultShareResidual,
			})
			require.NoError(t, err)
			require.True(t, prepared.entries[commonstate.PoolNameShare][commonstate.FakedContainerName].
				AllocationResult.Equals(wantShare))
		})
	}
}

func TestFrozenReclaimDefaultShareResidualKeepsNamedShareExact(t *testing.T) {
	t.Parallel()

	topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)
	dynamicConf := p.config.dynamicConfig.GetDynamicConfiguration()
	dynamicConf.EnableReclaim = false

	frozen := machine.NewCPUSet(2, 6)
	entries := state.PodEntries{
		commonstate.PoolNameReclaim: {
			commonstate.FakedContainerName: &state.AllocationInfo{
				AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
				AllocationResult: frozen,
			},
		},
		"named": {
			commonstate.FakedContainerName: &state.AllocationInfo{
				AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta("named"),
				AllocationResult: machine.NewCPUSet(1),
			},
		},
	}
	p.state.SetPodEntries(entries, false)
	resp := &advisorapi.ListAndWatchResponse{Entries: map[string]*advisorapi.CalculationEntries{
		commonstate.PoolNameShare: {Entries: map[string]*advisorapi.CalculationInfo{
			commonstate.FakedContainerName: {
				OwnerPoolName: commonstate.PoolNameShare,
				CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
					commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "share", Result: 7}}},
				},
			},
		}},
		"named": {Entries: map[string]*advisorapi.CalculationInfo{
			commonstate.FakedContainerName: {
				OwnerPoolName: "named",
				CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
					commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "named", Result: 7}}},
				},
			},
		}},
		commonstate.PoolNameReclaim: {Entries: map[string]*advisorapi.CalculationInfo{
			commonstate.FakedContainerName: {
				OwnerPoolName: commonstate.PoolNameReclaim,
				CalculationResultsByNumas: map[int64]*advisorapi.NumaCalculationResult{
					commonstate.FakedNUMAID: {Blocks: []*advisorapi.Block{{BlockId: "reclaim", Result: 2}}},
				},
			},
		}},
	}}
	constraint := newFrozenReclaimPlacementConstraint(entries, dynamicConf, false, false)

	_, _, err = p.generateBlockCPUSetWithCheckpointTransitionForAttempt(
		resp, nil, sets.NewInt(), dynamicConf, constraint, true)
	require.ErrorContains(t, err, "allocate normal share block: named pool: named")
	require.ErrorContains(t, err, "not enough cpus available to satisfy request")
}

func TestFrozenReclaimConstraintFailsAtPlannerCapacity(t *testing.T) {
	t.Parallel()

	all := machine.NewCPUSet(0, 1, 2, 3)
	descriptor := advisorBlockDescriptor{
		BlockID: "isolation", Class: advisorBlockClassShared, Quantity: 3,
		Eligible: all, Owners: []string{
			canonicalAdvisorBlockOwner(commonstate.PoolNamePrefixIsolation+"-pod", "pod", "main", ""),
		},
	}
	_, err := applyFrozenReclaimConstraintToDisjointDescriptors(
		[]advisorBlockDescriptor{descriptor}, frozenReclaimPlacementConstraint{
			entries: state.PodEntries{"pod": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
				PodUid: "pod", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
			}}}},
			cpus: machine.NewCPUSet(0, 1),
		})
	require.ErrorContains(t, err, "eligible capacity 2 is smaller than quantity 3")
	require.ErrorContains(t, err, "after excluding frozen reclaim 0-1")
}

func TestAllocateAdvisorSourceBlocksForCarveExcludesFrozenReclaim(t *testing.T) {
	t.Parallel()

	topology, err := machine.GenerateDummyCPUTopology(8, 1, 1)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithInitialization(topology, t.TempDir())
	require.NoError(t, err)
	p.state.SetPodEntries(state.PodEntries{
		"pod": {"main": &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{
			PodUid: "pod", ContainerName: "main", QoSLevel: consts.PodAnnotationQoSLevelSharedCores,
			OwnerPoolName: commonstate.PoolNamePrefixIsolation + "-pod",
		}}},
	}, false)

	blockCPUSet := advisorapi.NewBlockCPUSet()
	available := topology.CPUDetails.CPUs()
	remaining := available.Clone()
	frozen := machine.NewCPUSet(0, 4)

	err = p.allocateAdvisorSourceBlocksForCarveWithConstraint(
		[]*advisorapi.BlockInfo{{
			Block: advisorapi.Block{BlockId: "source", Result: 2},
			OwnerPoolEntryMap: map[string]advisorapi.BlockEntry{
				commonstate.PoolNameShare: {EntryName: commonstate.PoolNameShare, SubEntryName: commonstate.FakedContainerName},
			},
		}},
		[]*advisorapi.BlockInfo{{
			Block: advisorapi.Block{BlockId: "isolation", Result: 1},
			OwnerPoolEntryMap: map[string]advisorapi.BlockEntry{
				commonstate.PoolNamePrefixIsolation + "-pod": {EntryName: "pod", SubEntryName: "main"},
			},
		}},
		blockCPUSet, &available, &remaining, machine.NewCPUSet(),
		map[string]string{commonstate.PoolNameShare: "source"}, frozenReclaimPlacementConstraint{
			entries: p.state.GetPodEntries(), cpus: frozen,
		})
	require.NoError(t, err)
	require.True(t, blockCPUSet["source"].Intersection(frozen).IsEmpty(), "source=%s", blockCPUSet["source"])
}

func TestFrozenReclaimPrecommitWithExclusiveDedicatedLegacyOverlap(t *testing.T) {
	t.Parallel()

	// 96 CPUs across 2 NUMAs: NUMA0=0-23,48-71, NUMA1=24-47,72-95.
	topology, err := machine.GenerateDummyCPUTopology(96, 2, 2)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
	require.NoError(t, err)

	dynamicConf := p.config.dynamicConfig.GetDynamicConfiguration()
	dynamicConf.EnableReclaim = false
	dynamicConf.FillDefaultSharePoolWithNonReclaimCPUs = false

	reserved := machine.NewCPUSet(24, 72)
	p.config.reservedCPUs = reserved

	numa0 := topology.CPUDetails.CPUsInNUMANodes(0)
	numa1 := topology.CPUDetails.CPUsInNUMANodes(1)
	dedicatedCPUs := numa0.Difference(machine.NewCPUSet(22, 23, 70, 71)) // leave leftover cores on exclusive NUMA 0
	exclusiveLeftover := machine.NewCPUSet(22, 70)
	frozenReclaim := machine.NewCPUSet(26, 74)
	candidateReclaimNUMA1 := machine.NewCPUSet(28, 76)
	wantShare := numa1.Difference(reserved).Difference(frozenReclaim)

	committed := state.PodEntries{
		"dedicated-pod": {
			"main": {
				AllocationMeta: commonstate.AllocationMeta{
					PodUid:        "dedicated-pod",
					ContainerName: "main",
					QoSLevel:      consts.PodAnnotationQoSLevelDedicatedCores,
					OwnerPoolName: commonstate.PoolNameDedicated,
					Annotations: map[string]string{
						consts.PodAnnotationMemoryEnhancementNumaBinding:   consts.PodAnnotationMemoryEnhancementNumaBindingEnable,
						consts.PodAnnotationMemoryEnhancementNumaExclusive: consts.PodAnnotationMemoryEnhancementNumaExclusiveEnable,
					},
				},
				AllocationResult:         dedicatedCPUs.Clone(),
				OriginalAllocationResult: dedicatedCPUs.Clone(),
			},
		},
		"shared-pod": {
			"main": {
				AllocationMeta: commonstate.AllocationMeta{
					PodUid:        "shared-pod",
					ContainerName: "main",
					QoSLevel:      consts.PodAnnotationQoSLevelSharedCores,
					OwnerPoolName: commonstate.PoolNameShare,
				},
				AllocationResult:         wantShare.Clone(),
				OriginalAllocationResult: wantShare.Clone(),
			},
		},
		commonstate.PoolNameReclaim: {
			commonstate.FakedContainerName: {
				AllocationMeta:           commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
				AllocationResult:         frozenReclaim.Clone(),
				OriginalAllocationResult: frozenReclaim.Clone(),
			},
		},
		commonstate.PoolNameShare: {
			commonstate.FakedContainerName: {
				AllocationMeta:           commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameShare),
				AllocationResult:         wantShare.Clone(),
				OriginalAllocationResult: wantShare.Clone(),
			},
		},
	}
	require.NoError(t, p.normalizePendingCPUPartition(committed))
	machineState, err := generateMachineStateFromPodEntries(topology, committed, p.state.GetMachineState())
	require.NoError(t, err)
	require.NoError(t, p.state.Commit(state.StateUpdate{
		PodEntries:   committed,
		MachineState: machineState,
	}, state.CommitOptions{}))

	// Simulate legacy overlap candidate where reclaim overlaps dedicated CPUs and
	// leftover CPUs on exclusive NUMA 0, plus a different share-eligible core on NUMA 1.
	candidateReclaim := machine.NewCPUSet(0, 1).Union(exclusiveLeftover).Union(candidateReclaimNUMA1)
	candidateShare := wantShare.Difference(candidateReclaimNUMA1)
	candidate := committed.Clone()
	candidate[commonstate.PoolNameReclaim][commonstate.FakedContainerName].AllocationResult = candidateReclaim.Clone()
	candidate[commonstate.PoolNameReclaim][commonstate.FakedContainerName].OriginalAllocationResult = candidateReclaim.Clone()
	candidate[commonstate.PoolNameShare][commonstate.FakedContainerName].AllocationResult = candidateShare.Clone()
	candidate[commonstate.PoolNameShare][commonstate.FakedContainerName].OriginalAllocationResult = candidateShare.Clone()
	candidate["shared-pod"]["main"].AllocationResult = candidateShare.Clone()
	candidate["shared-pod"]["main"].OriginalAllocationResult = candidateShare.Clone()

	prepared, err := p.preparePendingCPUPartition(pendingCPUPartition{
		expectedRevision:             p.state.GetRevision(),
		entries:                      candidate,
		allowOverlap:                 false,
		disableDedicated:             false,
		source:                       "advisor apply",
		dynamicConfig:                dynamicConf,
		validateDefaultShareResidual: true,
	})
	require.NoError(t, err)

	gotReclaim := prepared.entries[commonstate.PoolNameReclaim][commonstate.FakedContainerName].AllocationResult
	gotShare := prepared.entries[commonstate.PoolNameShare][commonstate.FakedContainerName].AllocationResult
	require.True(t, gotReclaim.Equals(frozenReclaim), "reclaim=%s want=%s", gotReclaim, frozenReclaim)
	require.True(t, gotShare.Equals(wantShare), "share=%s want=%s", gotShare, wantShare)
	require.True(t, gotShare.Intersection(dedicatedCPUs).IsEmpty(), "share overlaps dedicated: %s", gotShare.Intersection(dedicatedCPUs))
	require.True(t, gotShare.Intersection(numa0).IsEmpty(), "share overlaps exclusive NUMA 0: %s", gotShare.Intersection(numa0))
	require.True(t, prepared.entries["shared-pod"]["main"].AllocationResult.Equals(wantShare))

	require.True(t, p.pendingAdvisorStateMatchesCommitted(&pendingAdvisorState{
		preCommitRevision: p.state.GetRevision(),
		entries:           candidate,
		allowOverlap:      false,
		disableDedicated:  false,
		dynamicConfig:     dynamicConf,
	}))
}
