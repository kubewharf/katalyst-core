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

package topology

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/model"
	cgroupclient "github.com/kubewharf/katalyst-core/pkg/util/cgroup/client"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func dormantSiblingCPUDetails() machine.CPUDetails {
	return machine.CPUDetails{
		0: {NUMANodeID: 0, CoreID: 0, SocketID: 0},
		1: {NUMANodeID: 0, CoreID: 1, SocketID: 0},
		2: {NUMANodeID: 1, CoreID: 2, SocketID: 1},
		3: {NUMANodeID: 1, CoreID: 3, SocketID: 1},
		4: {NUMANodeID: 0, CoreID: 0, SocketID: 0},
		5: {NUMANodeID: 0, CoreID: 1, SocketID: 0},
		6: {NUMANodeID: 1, CoreID: 2, SocketID: 1},
		7: {NUMANodeID: 1, CoreID: 3, SocketID: 1},
	}
}

func newDormantSiblingV1CgroupProvider(driver *fakeHierarchyDriver) *coordinatorSnapshotTestCgroup {
	cg := newTopologyFakeCgroup()
	cg.version = cgroupclient.CgroupVersionV1
	return &coordinatorSnapshotTestCgroup{topologyFakeCgroup: cg, driver: driver}
}

// TestDormantSiblingWithUnmanagedDescendantsConverges verifies the asymmetric
// cgroup v1 reclaim shape: one NUMA reclaim bucket is active, its sibling
// bucket is empty/dormant with a full-host physical containment envelope, and
// unmanaged sibling directories (reclaim/sibling-0, reclaim/sibling-1) exist
// under the reclaim root.
//
// Drain shrinks sibling-0/sibling-1 to the reclaim root's semantic target;
// Expand must use effective semantic/physical descendant targets and observed
// semantic ownership rather than the dormant-widened physical envelope, or the
// loop ping-pongs sibling-0/sibling-1 back to 0-7 every round until
// ErrRoundBudgetExceeded (limit=32 used=32).
func TestDormantSiblingWithUnmanagedDescendantsConverges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		primaryCPUs    string
		reclaim0CPUs   string
		reclaim1CPUs   string
		reclaim0Target machine.CPUSet
		reclaim1Target machine.CPUSet
		dormantRel     string
		activeRel      string
		activeCPUs     string
	}{
		{
			name:           "numa0_active_numa1_dormant",
			primaryCPUs:    "1-3,5-7",
			reclaim0CPUs:   "0,4",
			reclaim1CPUs:   "0-7",
			reclaim0Target: machine.MustParse("0,4"),
			reclaim1Target: machine.NewCPUSet(),
			dormantRel:     "reclaim/numa-1",
			activeRel:      "reclaim/numa-0",
			activeCPUs:     "0,4",
		},
		{
			name:           "numa0_dormant_numa1_active",
			primaryCPUs:    "0-1,3-5,7",
			reclaim0CPUs:   "0-7",
			reclaim1CPUs:   "2,6",
			reclaim0Target: machine.NewCPUSet(),
			reclaim1Target: machine.MustParse("2,6"),
			dormantRel:     "reclaim/numa-0",
			activeRel:      "reclaim/numa-1",
			activeCPUs:     "2,6",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dag, err := BuildDAG([]NodeSpec{
				{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse(tc.primaryCPUs), Mems: "0-1", TrustAnchor: true},
				{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse(tc.activeCPUs), Mems: "0-1", TrustAnchor: true},
				{Rel: "reclaim/numa-0", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: tc.reclaim0Target, Mems: "0", Metadata: map[string]string{"numa": "0"}},
				{Rel: "reclaim/numa-1", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: tc.reclaim1Target, Mems: "1", Metadata: map[string]string{"numa": "1"}},
			})
			require.NoError(t, err)

			driver := newFakeHierarchyDriver()
			driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, tc.primaryCPUs, "0-1")
			driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 2}, "0-7", "0-1")
			driver.add("reclaim/numa-0", CgroupIdentity{Device: 1, Inode: 3}, tc.reclaim0CPUs, "0")
			driver.add("reclaim/numa-1", CgroupIdentity{Device: 1, Inode: 4}, tc.reclaim1CPUs, "1")
			driver.add("reclaim/sibling-0", CgroupIdentity{Device: 1, Inode: 5}, "0-7", "0-1")
			driver.add("reclaim/sibling-1", CgroupIdentity{Device: 1, Inode: 6}, "0-7", "0-1")
			driver.markInactive("reclaim")
			driver.markInactive(tc.dormantRel)
			driver.markInactive("reclaim/sibling-0")
			driver.markInactive("reclaim/sibling-1")

			res, err := (TopologyCoordinator{}).Converge(context.Background(), CoordinatorInput{
				DAG:        dag,
				Cgroup:     newDormantSiblingV1CgroupProvider(driver),
				Mems:       "0-1",
				CPUDetails: dormantSiblingCPUDetails(),
			})
			require.NoError(t, err)
			require.True(t, res.Converged, "expected convergence, got state=%s report=%+v", res.State, res.ConvergenceReport)
			require.True(t, res.FinalSnapshotCurrent)
			require.Len(t, res.Rounds, 1, "expected 1-round convergence without Drain/Expand ping-pong")

			writesByRel := make(map[string]int)
			for _, w := range driver.writes {
				writesByRel[w.rel]++
			}
			require.Equal(t, 1, writesByRel["reclaim/sibling-0"], "sibling-0 should shrink once and never expand back")
			require.Equal(t, 1, writesByRel["reclaim/sibling-1"], "sibling-1 should shrink once and never expand back")
			require.Equal(t, 0, writesByRel[tc.dormantRel], "dormant bucket must not be written")
			require.Equal(t, tc.activeCPUs, driver.nodes["reclaim/sibling-0"].cpus.String())
			require.Equal(t, tc.activeCPUs, driver.nodes["reclaim/sibling-1"].cpus.String())
			require.Equal(t, "0-7", driver.nodes["reclaim"].cpus.String(), "reclaim root must keep physical containment envelope for dormant bucket")
			require.Equal(t, tc.activeCPUs, driver.nodes[tc.activeRel].cpus.String())
			require.Equal(t, "0-7", driver.nodes[tc.dormantRel].cpus.String())
		})
	}
}

// TestDormantSiblingRatioLimitedDrainDoesNotExpandUnmanagedIntoPrimary verifies
// that when an active reclaim bucket and unmanaged descendants grow while a
// sibling bucket is dormant (retaining a full-host physical envelope), Expand
// only authorizes CPUs released by primary plus exclusive semantic reclaim
// ownership.
func TestDormantSiblingRatioLimitedDrainDoesNotExpandUnmanagedIntoPrimary(t *testing.T) {
	t.Parallel()

	dag, err := BuildDAG([]NodeSpec{
		{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse("2-3,6-7"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim/numa-0", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0", Metadata: map[string]string{"numa": "0"}},
		{Rel: "reclaim/numa-1", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.NewCPUSet(), Mems: "1", Metadata: map[string]string{"numa": "1"}},
	})
	require.NoError(t, err)

	driver := newFakeHierarchyDriver()
	driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, "1-3,5-7", "0-1")
	driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 2}, "0-7", "0-1")
	driver.add("reclaim/numa-0", CgroupIdentity{Device: 1, Inode: 3}, "0,4", "0")
	driver.add("reclaim/numa-1", CgroupIdentity{Device: 1, Inode: 4}, "0-7", "1")
	driver.add("reclaim/sibling-0", CgroupIdentity{Device: 1, Inode: 5}, "0,4", "0-1")
	driver.add("reclaim/sibling-1", CgroupIdentity{Device: 1, Inode: 6}, "0,4", "0-1")
	driver.markInactive("reclaim")
	driver.markInactive("reclaim/numa-1")
	driver.markInactive("reclaim/sibling-0")
	driver.markInactive("reclaim/sibling-1")

	// Check a single BuildPhasePlan(PhaseExpand) before primary drains 1,5:
	// neither numa-0 nor sibling-0/sibling-1 may expand into 1,5 yet.
	cpuDetails := dormantSiblingCPUDetails()
	semantic, _, err := computeEffectiveTargets(dag, false, cpuDetails, nil, nil, nil)
	require.NoError(t, err)
	raw, err := newDormantCompleteSnapshotSource(driver, dag, NewBudgetTracker(ConvergenceBudget{}))(context.Background())
	require.NoError(t, err)
	materialized := materializeTargets(dag, raw, false, semantic)
	// Dormant ancestor semantic ownership must exclude future target CPUs (1,5)
	// so the cross-domain transfer edge Primary->Reclaim is preserved.
	require.Equal(t, "0,4", materialized.Snapshot.OwnershipByRel["reclaim"].String())
	drainPlan, err := BuildPhasePlan(PhasePlanInput{
		Kind:             PhaseDrain,
		DAG:              dag,
		Snapshot:         materialized.Snapshot,
		DesiredByRel:     materialized.PhysicalByRel,
		SemanticByRel:    materialized.SemanticByRel,
		DormantRels:      materialized.DormantRels,
		AllowedCPUs:      machine.MustParse("0-7"),
		CPUDetails:       cpuDetails,
		AllowEmptyTarget: false,
		Budget:           NewBudgetTracker(ConvergenceBudget{}),
	})
	require.NoError(t, err)
	require.Equal(t, "1,5", drainPlan.TransferGraph[DomainPrimary][DomainReclaim].String())
	expandPlan, err := BuildPhasePlan(PhasePlanInput{
		Kind:             PhaseExpand,
		DAG:              dag,
		Snapshot:         materialized.Snapshot,
		DesiredByRel:     materialized.PhysicalByRel,
		SemanticByRel:    materialized.SemanticByRel,
		DormantRels:      materialized.DormantRels,
		AllowedCPUs:      machine.MustParse("0-7"),
		CPUDetails:       cpuDetails,
		AllowEmptyTarget: false,
		Budget:           NewBudgetTracker(ConvergenceBudget{}),
	})
	require.NoError(t, err)
	require.Equal(t, "0,4", expandPlan.TargetByRel["reclaim/numa-0"].CPUs.String())
	require.Equal(t, "0,4", expandPlan.TargetByRel["reclaim/sibling-0"].CPUs.String())
	require.Equal(t, "0,4", expandPlan.TargetByRel["reclaim/sibling-1"].CPUs.String())

	// Full coordinator run with ratio-limited drain converges cleanly.
	driver.witnessAuthorizedExpansions = map[string]machine.CPUSet{
		"reclaim/numa-0":    machine.MustParse("1,5"),
		"reclaim/sibling-0": machine.MustParse("1,5"),
		"reclaim/sibling-1": machine.MustParse("1,5"),
	}
	res, err := (TopologyCoordinator{}).Converge(context.Background(), CoordinatorInput{
		DAG:        dag,
		Cgroup:     newDormantSiblingV1CgroupProvider(driver),
		Mems:       "0-1",
		CPUDetails: cpuDetails,
		DrainSelection: DrainSelectionPolicy{
			MaxCPUsDrainRatio: 0.25,
		},
	})
	require.NoError(t, err)
	require.True(t, res.Converged, "expected convergence, got state=%s report=%+v", res.State, res.ConvergenceReport)
	require.Equal(t, "2-3,6-7", driver.nodes["primary"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/numa-0"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/sibling-0"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/sibling-1"].cpus.String())
	require.Equal(t, "0-7", driver.nodes["reclaim"].cpus.String())
	require.Equal(t, "0-7", driver.nodes["reclaim/numa-1"].cpus.String())
}

// TestDormantSiblingExplicitDynamicChildTakesPrecedence verifies that an
// explicit DynamicByRel target under an unmanaged descendant continues to take
// precedence over the ancestor's semantic target when a sibling bucket is
// dormant.
func TestDormantSiblingExplicitDynamicChildTakesPrecedence(t *testing.T) {
	t.Parallel()

	dag, err := BuildDAG([]NodeSpec{
		{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse("2-3,6-7"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim/numa-0", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0", Metadata: map[string]string{"numa": "0"}},
		{Rel: "reclaim/numa-1", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.NewCPUSet(), Mems: "1", Metadata: map[string]string{"numa": "1"}},
	})
	require.NoError(t, err)

	driver := newFakeHierarchyDriver()
	driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, "2-3,6-7", "0-1")
	driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 2}, "0-7", "0-1")
	driver.add("reclaim/numa-0", CgroupIdentity{Device: 1, Inode: 3}, "0-1,4-5", "0")
	driver.add("reclaim/numa-1", CgroupIdentity{Device: 1, Inode: 4}, "0-7", "1")
	driver.add("reclaim/sibling-0", CgroupIdentity{Device: 1, Inode: 5}, "0-7", "0-1")
	driver.add("reclaim/sibling-0/leaf-a", CgroupIdentity{Device: 1, Inode: 6}, "0-1", "0")
	driver.markInactive("reclaim")
	driver.markInactive("reclaim/numa-1")
	driver.markInactive("reclaim/sibling-0")
	driver.witnessAuthorizedExpansions = map[string]machine.CPUSet{
		"reclaim/sibling-0":        machine.MustParse("1,5"),
		"reclaim/sibling-0/leaf-a": machine.MustParse("4"),
	}

	res, err := (TopologyCoordinator{}).Converge(context.Background(), CoordinatorInput{
		DAG:        dag,
		Cgroup:     newDormantSiblingV1CgroupProvider(driver),
		Mems:       "0-1",
		CPUDetails: dormantSiblingCPUDetails(),
		ExpectedCPUSetByRel: map[string]machine.CPUSet{
			"reclaim/sibling-0/leaf-a": machine.MustParse("0,4"),
		},
	})
	require.NoError(t, err)
	require.True(t, res.Converged, "expected convergence, got state=%s report=%+v", res.State, res.ConvergenceReport)
	require.LessOrEqual(t, len(res.Rounds), 2)
	require.Equal(t, "0,4", driver.nodes["reclaim/sibling-0/leaf-a"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/sibling-0"].cpus.String())
	require.Equal(t, "0-7", driver.nodes["reclaim"].cpus.String())
}

// TestCrossDomainOverlapV1NonEmptyLeavesConvergeWithoutDeadlock verifies that
// when two domains physically overlap on cgroup v1 (allowEmptyTarget=false) with
// non-empty unmanaged leaves holding cross-domain CPUs, Expand still allows
// each leaf to borrow CPUs already observed within its own domain so both
// domains can drain and converge instead of deadlocking.
func TestCrossDomainOverlapV1NonEmptyLeavesConvergeWithoutDeadlock(t *testing.T) {
	t.Parallel()

	dag, err := BuildDAG([]NodeSpec{
		{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse("0-1"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse("2-3"), Mems: "0-1", TrustAnchor: true},
	})
	require.NoError(t, err)

	cpuDetails := machine.CPUDetails{
		0: {NUMANodeID: 0, CoreID: 0, SocketID: 0},
		1: {NUMANodeID: 0, CoreID: 1, SocketID: 0},
		2: {NUMANodeID: 1, CoreID: 2, SocketID: 1},
		3: {NUMANodeID: 1, CoreID: 3, SocketID: 1},
	}

	driver := newFakeHierarchyDriver()
	driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, "0-3", "0-1")
	driver.add("primary/leaf", CgroupIdentity{Device: 1, Inode: 2}, "2-3", "0-1")
	driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 3}, "0-3", "0-1")
	driver.add("reclaim/leaf", CgroupIdentity{Device: 1, Inode: 4}, "0-1", "0-1")
	// Both leaves expand into CPUs already physically observed inside their own
	// domain so the subsequent drain can converge.
	driver.witnessAuthorizedExpansions = map[string]machine.CPUSet{
		"primary/leaf": machine.MustParse("0-1"),
		"reclaim/leaf": machine.MustParse("2-3"),
	}

	res, err := (TopologyCoordinator{}).Converge(context.Background(), CoordinatorInput{
		DAG:        dag,
		Cgroup:     newDormantSiblingV1CgroupProvider(driver),
		Mems:       "0-1",
		CPUDetails: cpuDetails,
	})
	require.NoError(t, err)
	require.True(t, res.Converged, "expected convergence without deadlock, got state=%s report=%+v", res.State, res.ConvergenceReport)
	require.Equal(t, "0-1", driver.nodes["primary"].cpus.String())
	require.Equal(t, "0-1", driver.nodes["primary/leaf"].cpus.String())
	require.Equal(t, "2-3", driver.nodes["reclaim"].cpus.String())
	require.Equal(t, "2-3", driver.nodes["reclaim/leaf"].cpus.String())
}

// TestDormantParentSafeNarrowedDesiredNotWidenedByUnmanagedDescendant verifies
// that when DesiredByRel is narrowed below SemanticByRel (as ParentSafe
// adjustedReclaimProjection does when shedding overshoot CPUs), unmanaged
// descendants under a dormant ancestor stay within DesiredByRel∩SemanticByRel
// instead of expanding into the shed CPUs.
func TestDormantParentSafeNarrowedDesiredNotWidenedByUnmanagedDescendant(t *testing.T) {
	t.Parallel()

	dag, err := BuildDAG([]NodeSpec{
		{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse("2-3,6-7"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim/numa-0", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0", Metadata: map[string]string{"numa": "0"}},
		{Rel: "reclaim/numa-1", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.NewCPUSet(), Mems: "1", Metadata: map[string]string{"numa": "1"}},
	})
	require.NoError(t, err)

	driver := newFakeHierarchyDriver()
	driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, "2-3,6-7", "0-1")
	driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 2}, "0-7", "0-1")
	driver.add("reclaim/numa-0", CgroupIdentity{Device: 1, Inode: 3}, "0,4", "0")
	driver.add("reclaim/numa-1", CgroupIdentity{Device: 1, Inode: 4}, "0-7", "1")
	driver.add("reclaim/sibling-0", CgroupIdentity{Device: 1, Inode: 5}, "0,4", "0-1")
	driver.markInactive("reclaim")
	driver.markInactive("reclaim/numa-1")
	driver.markInactive("reclaim/sibling-0")

	cpuDetails := dormantSiblingCPUDetails()
	semantic, _, err := computeEffectiveTargets(dag, false, cpuDetails, nil, nil, nil)
	require.NoError(t, err)
	raw, err := newDormantCompleteSnapshotSource(driver, dag, NewBudgetTracker(ConvergenceBudget{}))(context.Background())
	require.NoError(t, err)
	materialized := materializeTargets(dag, raw, false, semantic)
	require.NotEmpty(t, materialized.DormantRels)

	// Simulate ParentSafe projection narrowing DesiredByRel while SemanticByRel
	// remains untouched.
	narrowedDesired := model.CloneCPUSetMap(materialized.PhysicalByRel)
	narrowedDesired["reclaim"] = machine.MustParse("0,4")
	narrowedDesired["reclaim/numa-0"] = machine.MustParse("0,4")

	expandPlan, err := BuildPhasePlan(PhasePlanInput{
		Kind:             PhaseExpand,
		DAG:              dag,
		Snapshot:         materialized.Snapshot,
		DesiredByRel:     narrowedDesired,
		SemanticByRel:    materialized.SemanticByRel,
		DormantRels:      materialized.DormantRels,
		AllowedCPUs:      machine.MustParse("0-7"),
		CPUDetails:       cpuDetails,
		AllowEmptyTarget: false,
		Budget:           NewBudgetTracker(ConvergenceBudget{}),
	})
	require.NoError(t, err)
	require.Equal(t, "1,5", expandPlan.AllowedEntering[DomainReclaim].String())
	require.Equal(t, "0,4", expandPlan.TargetByRel["reclaim/numa-0"].CPUs.String())
	require.Equal(t, "0,4", expandPlan.TargetByRel["reclaim/sibling-0"].CPUs.String(),
		"unmanaged descendant must not widen past narrowed DesiredByRel")
}

// TestDormantUnownedCPUsAuthorizedForOwnDomainWithoutWitness verifies that a
// domain's own dormant v1 containment envelope does not block that domain from
// claiming CPUs that are uniquely desired by it and physically absent from all
// other domains.
func TestDormantUnownedCPUsAuthorizedForOwnDomainWithoutWitness(t *testing.T) {
	t.Parallel()

	dag, err := BuildDAG([]NodeSpec{
		{Rel: "primary", Role: TopoNodeRolePrimary, Domain: DomainPrimary, CPUs: machine.MustParse("2-3,6-7"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim", Role: TopoNodeRoleReclaim, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0-1", TrustAnchor: true},
		{Rel: "reclaim/numa-0", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.MustParse("0-1,4-5"), Mems: "0", Metadata: map[string]string{"numa": "0"}},
		{Rel: "reclaim/numa-1", ParentRel: "reclaim", Role: TopoNodeRoleReclaimNUMABucket, Domain: DomainReclaim, CPUs: machine.NewCPUSet(), Mems: "1", Metadata: map[string]string{"numa": "1"}},
	})
	require.NoError(t, err)

	driver := newFakeHierarchyDriver()
	driver.add("primary", CgroupIdentity{Device: 1, Inode: 1}, "2-3,6-7", "0-1")
	driver.add("reclaim", CgroupIdentity{Device: 1, Inode: 2}, "0-7", "0-1")
	driver.add("reclaim/numa-0", CgroupIdentity{Device: 1, Inode: 3}, "0,4", "0")
	driver.add("reclaim/numa-1", CgroupIdentity{Device: 1, Inode: 4}, "0-7", "1")
	driver.add("reclaim/sibling-0", CgroupIdentity{Device: 1, Inode: 5}, "0,4", "0-1")
	driver.markInactive("reclaim")
	driver.markInactive("reclaim/numa-1")
	driver.markInactive("reclaim/sibling-0")

	cpuDetails := dormantSiblingCPUDetails()
	semantic, _, err := computeEffectiveTargets(dag, false, cpuDetails, nil, nil, nil)
	require.NoError(t, err)
	raw, err := newDormantCompleteSnapshotSource(driver, dag, NewBudgetTracker(ConvergenceBudget{}))(context.Background())
	require.NoError(t, err)
	materialized := materializeTargets(dag, raw, false, semantic)

	gate, err := NewDomainGate(
		"dormant-own-domain",
		materialized.Snapshot,
		desiredDomainUnions(dag, materialized.SemanticByRel),
		machine.MustParse("0-7"),
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, "1,5", gate.AllowedEntering(DomainReclaim).String())
	require.True(t, gate.AllowedEntering(DomainPrimary).IsEmpty())

	// CPUs 1,5 are unowned by primary and authorized directly by DomainGate.
	driver.witnessAuthorizedExpansions = map[string]machine.CPUSet{
		"reclaim/numa-0":    machine.MustParse("1,5"),
		"reclaim/sibling-0": machine.MustParse("1,5"),
	}
	res, err := (TopologyCoordinator{}).Converge(context.Background(), CoordinatorInput{
		DAG:        dag,
		Cgroup:     newDormantSiblingV1CgroupProvider(driver),
		Mems:       "0-1",
		CPUDetails: cpuDetails,
	})
	require.NoError(t, err)
	require.True(t, res.Converged, "expected convergence, got state=%s report=%+v", res.State, res.ConvergenceReport)
	require.Equal(t, "2-3,6-7", driver.nodes["primary"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/numa-0"].cpus.String())
	require.Equal(t, "0-1,4-5", driver.nodes["reclaim/sibling-0"].cpus.String())
	require.Equal(t, "0-7", driver.nodes["reclaim"].cpus.String())
	require.Equal(t, "0-7", driver.nodes["reclaim/numa-1"].cpus.String())
}
