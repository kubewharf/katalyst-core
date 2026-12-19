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

package cpusettopology

import (
	"context"
	"errors"
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	commonstate "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	api "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/api"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/model"
	utils "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/utils"
	state "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	cpusetutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/util"
	bulkheadconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/qrm/bulkhead"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	metapod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func BenchmarkAdmissionSharedOccupancyOverlap(b *testing.B) {
	topo, err := machine.GenerateDummyCPUTopology(12, 2, 2)
	if err != nil {
		b.Fatal(err)
	}
	owner := model.CPUSetPoolIdentity{Kind: model.CPUSetPoolKindShare, Name: "share"}
	active := &state.AllocationInfo{
		AllocationMeta: commonstate.AllocationMeta{
			QoSLevel: "shared_cores",
			Annotations: map[string]string{
				"numa_binding": "true", "numa_hint": "0", "cpuset_pool": "transient",
			},
		},
		RampUp: true, AllocationResult: topo.CPUDetails.CPUsInNUMANodes(0),
	}
	pool, err := active.GetSpecifiedNUMABindingPoolName()
	if err != nil {
		b.Fatal(err)
	}
	other := model.CPUSetPoolIdentity{Kind: model.CPUSetPoolKindShare, Name: pool}
	allocation := &state.AllocationInfo{}
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			entries := state.PodEntries{"active": {"main": active}}
			for i := 0; i < n; i++ {
				entries[fmt.Sprint(i)] = state.ContainerEntries{"main": allocation}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				index := admissionOccupancyIndex{entries: entries}
				for j := 0; j < n; j++ {
					if !index.sharedOverlapAllowed(topo, allocation, owner, other, active.AllocationResult) {
						b.Fatal("lost valid transient occupancy")
					}
				}
			}
		})
	}
}

// Ramp-up uses a temporary allocation, not the requested named pool's capacity.
func TestAdmissionNonbindingRampUpOccupancyRepair(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing-default", "narrow-default", "named-resident", "named-steady", "same-package", "package-conflict", "dedicated-conflict", "isolation-conflict", "growth", "ancestor-growth"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			topo := &machine.CPUTopology{NumCPUs: 12, NumCores: 6, NumSockets: 2, NumNUMANodes: 2, CPUDetails: machine.CPUDetails{}}
			for cpu := 0; cpu < 12; cpu++ {
				topo.CPUDetails[cpu] = machine.CPUTopoInfo{NUMANodeID: cpu / 6, SocketID: cpu / 6, CoreID: cpu / 2}
			}
			target, current, reclaim := machine.MustParse("8-11"), machine.MustParse("2-5,8-11"), machine.MustParse("0-1,6-7")
			s := state.NewCPUPluginState(topo)
			s.SetAllowSharedCoresOverlapReclaimedCores(false)
			ai := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "source", PodNamespace: "default", PodName: "source", ContainerName: "main", QoSLevel: "shared_cores", Annotations: map[string]string{"numa_binding": "false", "cpuset_pool": "named"}}, RampUp: true, AllocationResult: target.Clone()}
			if name == "named-steady" {
				ai.RampUp, ai.OwnerPoolName = false, "named"
				target = machine.NewCPUSet(8)
				ai.AllocationResult = target.Clone()
			}
			if err := s.SetAllocationInfo("source", "main", ai); err != nil {
				t.Fatal(err)
			}
			if name == "same-package" {
				ai.Annotations["katalyst.kubewharf.io/resource_package"] = "package"
			}
			if name == "growth" {
				current = machine.NewCPUSet(8)
			}
			pools := map[string]machine.CPUSet{"named": machine.NewCPUSet(8), "reclaim": reclaim}
			if name == "same-package" {
				delete(pools, "named")
				pools["package/named"] = machine.NewCPUSet(8)
			}
			if name == "package-conflict" {
				pools["package/other"] = machine.NewCPUSet(9)
			}
			if name == "narrow-default" {
				pools["share"] = machine.NewCPUSet(9)
			}
			if name == "named-resident" {
				pools["share"] = target.Clone()
			}
			for n, cpus := range pools {
				if err := s.SetAllocationInfo(n, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: n, OwnerPoolName: n}, AllocationResult: cpus.Clone()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetAllocationInfo("source", "main", ai); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "dedicated-conflict", "isolation-conflict":
				other := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "hard", PodNamespace: "default", PodName: "hard", ContainerName: "main", QoSLevel: "dedicated_cores", OwnerPoolName: "dedicated"}, AllocationResult: machine.NewCPUSet(9)}
				if name == "isolation-conflict" {
					other.QoSLevel, other.OwnerPoolName = "shared_cores", "isolation-hard"
				}
				if err := s.SetAllocationInfo("hard", "main", other); err != nil {
					t.Fatal(err)
				}
			}
			active := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "active", PodNamespace: "default", PodName: "active", ContainerName: "main", QoSLevel: "shared_cores", Annotations: map[string]string{"numa_binding": "true", "numa_hint": "0", "cpuset_pool": "binding"}}, RampUp: true, AllocationResult: machine.MustParse("2-5")}
			if err := s.SetAllocationInfo("active", "main", active); err != nil {
				t.Fatal(err)
			}
			d, _ := utils.BuildCPUSetPartitionView(s, topo, utils.CPUSetPartitionViewOptions{})
			rel, scope := "primary/podsource/source", "primary/podsource"
			cg := &fakeCgroupClient{existing: map[string]bool{}, cpus: map[string]machine.CPUSet{"primary": current.Clone(), "reclaim": reclaim.Clone(), scope: current.Clone(), rel: current.Clone(), scope + "/sandbox": current.Clone(), "primary/podactive": machine.MustParse("2-5"), "primary/podactive/active": machine.MustParse("2-5")}, children: map[string][]string{"primary": {"podsource", "podactive"}, scope: {"source", "sandbox"}, "primary/podactive": {"active"}}}
			for r := range cg.cpus {
				cg.existing[r] = true
			}
			pods := []*v1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: types.UID("source")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed, ContainerStatuses: []v1.ContainerStatus{{Name: "main", ContainerID: "containerd://source"}}}}, {ObjectMeta: metav1.ObjectMeta{UID: types.UID("active")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed, ContainerStatuses: []v1.ContainerStatus{{Name: "main", ContainerID: "containerd://active"}}}}}
			p := &CPUSetTopologyPlugin{cfg: bulkheadconfig.BulkheadConfiguration{BulkheadPrimaryRelPath: "primary", BulkheadReclaimRelPaths: []string{"reclaim"}, BulkheadReclaimNumaPrefixes: []string{"reclaim/numa-"}}, cgroup: cg, resolveContainerRel: func(uid, cid string) (string, error) { return "primary/pod" + uid + "/" + cid, nil }}
			in := api.HandlerContext{CPUSetAdjustmentHandlerCtx: cpusetutil.CPUSetAdjustmentHandlerCtx{State: s, Mode: cpusetutil.CPUSetAdjustmentModeAdmission, Topology: topo, MetaServer: &metaserver.MetaServer{MetaAgent: &agent.MetaAgent{PodFetcher: &metapod.PodFetcherStub{PodList: pods}}}}, DesiredView: d, AppliedView: d.ToAppliedView(), ProjectPendingToDesiredNonReclaim: true}
			if name == "ancestor-growth" {
				cg.cpus[scope] = machine.NewCPUSet(8)
			}
			beforeView := d.DeepCopy()
			beforeCPUs := model.CloneCPUSetMap(cg.cpus)
			var got api.TopologyResult
			err := p.runNormalAdjustment(context.Background(), in, func(v api.TopologyResult) { got = v })
			legal := name == "missing-default" || name == "narrow-default" || name == "named-resident" || name == "named-steady" || name == "same-package"
			if !legal {
				if err == nil || got.AppliedView != nil || len(cg.writeOrder) != 0 {
					t.Fatalf("invalid repair accepted: err=%v result=%+v writes=%v", err, got, cg.writeOrder)
				}
				for r, before := range beforeCPUs {
					if !cg.cpus[r].Equals(before) {
						t.Fatalf("failed repair changed %s", r)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(d.PoolOwners) != len(beforeView.PoolOwners) {
				t.Fatal("repair manufactured pool capacity")
			}
			for owner, before := range beforeView.PoolOwners {
				if !d.PoolOwners[owner].ExpectedCPUSet.Equals(before.ExpectedCPUSet) {
					t.Fatal("repair changed canonical capacity")
				}
			}
			if got.AppliedView == nil || !cg.cpus[rel].Equals(target) || !cg.cpus[scope].Equals(target) || !cg.cpus[scope+"/sandbox"].Equals(target) || len(cg.writeOrder) == 0 {
				t.Fatalf("pure shrink not materialized: result=%+v cpus=%v writes=%v", got, cg.cpus, cg.writeOrder)
			}
			if !cg.cpus["reclaim"].Equals(reclaim) || !s.GetAllocationInfo("source", "main").AllocationResult.Equals(target) || s.GetAllocationInfo("source", "main").RampUp != ai.RampUp {
				t.Fatal("occupancy repair changed capacity or lifecycle")
			}
		})
	}
}

// An inherited or transient mask is occupancy to shrink, not donor capacity.
func TestAdmissionFreshOccupancyShrinkDoesNotRequireHistoricalCapacity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		ramp, history bool
	}{
		{name: "materialized-shared"},
		{name: "ramp-exit-isolation", history: true},
		{name: "active-snb", ramp: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topo, err := machine.GenerateDummyCPUTopology(12, 2, 2)
			if err != nil {
				t.Fatal(err)
			}
			all := topo.CPUDetails.CPUs()
			target := machine.MustParse("2-3,8-9")
			if tc.ramp {
				target = machine.MustParse("0-2,6-8")
			}
			occupied := machine.MustParse("4,10")
			current := target.Union(occupied)
			reclaim := all.Difference(current)
			s := state.NewCPUPluginState(topo)
			ai := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "source", PodNamespace: "default", PodName: "source", ContainerName: "main", OwnerPoolName: "share", QoSLevel: "shared_cores"}, AllocationResult: target.Clone(), RampUp: tc.ramp}
			if tc.ramp {
				ai.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0"}
			}
			if err := s.SetAllocationInfo("source", "main", ai); err != nil {
				t.Fatal(err)
			}
			d := model.NewDesiredView()
			d.DesiredReclaimEffective = reclaim
			d.ReclaimEffective = reclaim
			d.DesiredNonReclaimPool = current
			d.NonReclaimPool = current
			d.ContainerCPUSetByPod["source"] = map[string]machine.CPUSet{"main": target}
			owner, _ := utils.LeafPoolIdentityForAllocation(ai)
			if tc.ramp {
				d.TransientProtectedNonReclaim = target
			} else {
				d.PoolOwners[owner] = model.DesiredPoolOwner{ExpectedCPUSet: target}
			}
			ex := model.CPUSetPoolIdentity{Kind: model.CPUSetPoolKindIsolation, PodNamespace: "default", PodName: "incumbent"}
			d.PoolOwners[ex] = model.DesiredPoolOwner{ExpectedCPUSet: occupied}
			a := d.ToAppliedView()
			if !tc.ramp {
				a.PoolProjection.CPUSetByIdentity[owner] = target.Clone()
			}
			rel := "primary/podsource/main"
			scope := "primary/podsource"
			cg := &fakeCgroupClient{existing: map[string]bool{rel: true, scope: true}, cpus: map[string]machine.CPUSet{rel: current, scope: current}, children: map[string][]string{scope: {"main"}}}
			if tc.history {
				id := pluginFakeIdentity(rel)
				a.RelProofByRel[rel] = model.CgroupRelProof{Device: id.Device, Inode: id.Inode, CPUSet: current}
			}
			pods := []*v1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: types.UID("source")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed, ContainerStatuses: []v1.ContainerStatus{{Name: "main", ContainerID: "containerd://main"}}}}}
			in := api.HandlerContext{CPUSetAdjustmentHandlerCtx: cpusetutil.CPUSetAdjustmentHandlerCtx{State: s, Topology: topo, MetaServer: &metaserver.MetaServer{MetaAgent: &agent.MetaAgent{PodFetcher: &metapod.PodFetcherStub{PodList: pods}}}}, DesiredView: d, AppliedView: a}
			p := &CPUSetTopologyPlugin{cfg: bulkheadconfig.BulkheadConfiguration{BulkheadPrimaryRelPath: "primary"}, cgroup: cg}
			if tc.ramp && !ai.CheckSharedNUMABinding() {
				t.Fatal("fixture is not SNB")
			}
			e := &expectedCPUSetBuildResult{FreshPodsByUID: map[string]*v1.Pod{"source": pods[0]}, ExpectedByRel: map[string]machine.CPUSet{rel: target}, CurrentByRel: map[string]machine.CPUSet{rel: current}, DeferredLeafByRel: map[string]machine.CPUSet{}, LifecycleProofs: containerLifecycleProofSet{OrderedProofs: []containerLifecycleProof{{PodUID: "source", ContainerName: "main", ContainerID: "main", RelativePath: rel, DesiredCPUSet: target, State: containerLifecycleResolved}}}}
			handoff, err := p.reclassifyAdmissionDeferredLeaves(context.Background(), in, reclaim, e, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(handoff) != 0 {
				t.Fatal("pure shrink must not claim reclaim capacity")
			}
			if !e.AdmissionSourceCPUSetByRel[rel].Equals(target) || !e.AdmissionSourceCPUSetByRel[scope].Equals(target) {
				t.Fatalf("repair closure missing: %v", e.AdmissionSourceCPUSetByRel)
			}
			if e.RequiredIdentityByRel[rel] != pluginFakeIdentity(rel) || e.RequiredIdentityByRel[scope] != pluginFakeIdentity(scope) {
				t.Fatal("fresh leaf/ancestor identity missing")
			}
			if len(cg.writeOrder) != 0 {
				t.Fatal("classification wrote physical state")
			}
		})
	}
}

func TestAdmissionOccupancyShrinkWithCanonicalSharedOwners(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"active-snb", "active-snb-with-default-share", "shared-with-active-snb", "same-package-transient", "steady-control", "resident-overlap", "partial-transient-overlap", "package-overlap", "named-transient-overlap", "named-resident-overlap", "named-partial-transient", "named-snb-transient", "wrong-numa", "dedicated-overlap", "exclusive-dnb-overlap", "isolation-overlap", "growth-not-shrink", "reclaim-not-shrink"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			topo := &machine.CPUTopology{NumCPUs: 12, NumCores: 6, NumSockets: 2, NumNUMANodes: 2, CPUDetails: machine.CPUDetails{}}
			for cpu := 0; cpu < 12; cpu++ {
				topo.CPUDetails[cpu] = machine.CPUTopoInfo{NUMANodeID: cpu / 6, SocketID: cpu / 6, CoreID: cpu / 2}
			}
			target, extra, reclaim := machine.MustParse("2-3"), machine.MustParse("4-5"), machine.MustParse("0-1,6-7")
			current := target.Union(extra)
			if name == "growth-not-shrink" {
				current = machine.NewCPUSet(2)
			}
			if name == "reclaim-not-shrink" {
				current = current.Union(reclaim)
			}
			s := state.NewCPUPluginState(topo)
			s.SetAllowSharedCoresOverlapReclaimedCores(false)
			ai := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "source", PodNamespace: "default", PodName: "source", ContainerName: "main", OwnerPoolName: "share", QoSLevel: "shared_cores"}, AllocationResult: target.Clone()}
			if name == "active-snb" || name == "active-snb-with-default-share" || name == "wrong-numa" {
				ai.RampUp, ai.OwnerPoolName = true, ""
				ai.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0"}
				if name == "wrong-numa" {
					ai.Annotations["numa_hint"] = "1"
				}
			}
			if name == "named-snb-transient" {
				ai.OwnerPoolName = "source-NUMA0"
				ai.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0", "cpuset_pool": "source"}
			}
			if name == "same-package-transient" {
				ai.OwnerPoolName = "package/share"
				ai.Annotations = map[string]string{"katalyst.kubewharf.io/resource_package": "package"}
			}
			if err := s.SetAllocationInfo("source", "main", ai); err != nil {
				t.Fatal(err)
			}
			share := target
			if (ai.RampUp && name != "active-snb-with-default-share") || name == "named-snb-transient" {
				share = extra
			}
			for pool, cpus := range map[string]machine.CPUSet{"share": share, "reclaim": reclaim} {
				if err := s.SetAllocationInfo(pool, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: pool, OwnerPoolName: pool}, AllocationResult: cpus.Clone()}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "same-package-transient" {
				if err := s.SetAllocationInfo("share", "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "share", OwnerPoolName: "share"}, AllocationResult: extra.Clone()}); err != nil {
					t.Fatal(err)
				}
				if err := s.SetAllocationInfo("package/share", "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "package/share", OwnerPoolName: "package/share"}, AllocationResult: target.Clone()}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "named-snb-transient" {
				if err := s.SetAllocationInfo(ai.OwnerPoolName, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: ai.OwnerPoolName, OwnerPoolName: ai.OwnerPoolName}, AllocationResult: target.Clone()}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "shared-with-active-snb" || name == "same-package-transient" || name == "partial-transient-overlap" || name == "resident-overlap" || name == "package-overlap" || name == "named-transient-overlap" || name == "named-resident-overlap" || name == "named-partial-transient" || name == "named-snb-transient" {
				other := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "active", PodNamespace: "default", PodName: "active", ContainerName: "main", QoSLevel: "shared_cores", Annotations: map[string]string{"numa_binding": "true", "numa_hint": "0"}}, RampUp: true, AllocationResult: target.Clone()}
				poolName := "share-NUMA0"
				if name == "package-overlap" || name == "same-package-transient" {
					other.Annotations["katalyst.kubewharf.io/resource_package"] = "package"
				}
				if name == "partial-transient-overlap" {
					other.AllocationResult = machine.NewCPUSet(2)
					poolName := "share-NUMA0"
					if err := s.SetAllocationInfo(poolName, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: poolName, OwnerPoolName: poolName}, AllocationResult: machine.NewCPUSet(3)}); err != nil {
						t.Fatal(err)
					}
				}
				if name == "named-transient-overlap" || name == "named-resident-overlap" || name == "named-partial-transient" || name == "named-snb-transient" {
					other.Annotations["cpuset_pool"] = "named"
					if name == "named-resident-overlap" || name == "named-partial-transient" {
						resident := target.Clone()
						if name == "named-partial-transient" {
							other.AllocationResult = machine.NewCPUSet(2)
							resident = machine.NewCPUSet(3)
						}
						if err := s.SetAllocationInfo("named-NUMA0", "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "named-NUMA0", OwnerPoolName: "named-NUMA0"}, AllocationResult: resident}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := s.SetAllocationInfo("active", "main", other); err != nil {
					t.Fatal(err)
				}
				if name == "resident-overlap" {
					if err := s.SetAllocationInfo(poolName, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: poolName, OwnerPoolName: poolName}, AllocationResult: target.Clone()}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if name == "dedicated-overlap" || name == "exclusive-dnb-overlap" || name == "isolation-overlap" {
				other := ai.Clone()
				other.PodUid, other.PodName = "exclusive", "exclusive"
				other.QoSLevel, other.OwnerPoolName = "dedicated_cores", "dedicated"
				if name == "exclusive-dnb-overlap" {
					other.Annotations = map[string]string{"numa_binding": "true", "numa_exclusive": "true", "numa_hint": "0"}
				}
				if name == "isolation-overlap" {
					other.QoSLevel, other.OwnerPoolName = "shared_cores", "isolation-exclusive"
				}
				if err := s.SetAllocationInfo(other.PodUid, "main", other); err != nil {
					t.Fatal(err)
				}
			}
			d, _ := utils.BuildCPUSetPartitionView(s, topo, utils.CPUSetPartitionViewOptions{})
			rel, scope := "primary/podsource/main", "primary/podsource"
			cg := &fakeCgroupClient{existing: map[string]bool{rel: true, scope: true}, cpus: map[string]machine.CPUSet{rel: current, scope: current}, children: map[string][]string{scope: {"main"}}}
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("source")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed, ContainerStatuses: []v1.ContainerStatus{{Name: "main", ContainerID: "containerd://main"}}}}
			in := api.HandlerContext{CPUSetAdjustmentHandlerCtx: cpusetutil.CPUSetAdjustmentHandlerCtx{State: s, Topology: topo}, DesiredView: d, AppliedView: d.ToAppliedView()}
			p := &CPUSetTopologyPlugin{cfg: bulkheadconfig.BulkheadConfiguration{BulkheadPrimaryRelPath: "primary"}, cgroup: cg}
			e := &expectedCPUSetBuildResult{FreshPodsByUID: map[string]*v1.Pod{"source": pod}, ExpectedByRel: map[string]machine.CPUSet{rel: target}, CurrentByRel: map[string]machine.CPUSet{rel: current}, DeferredLeafByRel: map[string]machine.CPUSet{}, LifecycleProofs: containerLifecycleProofSet{OrderedProofs: []containerLifecycleProof{{PodUID: "source", ContainerName: "main", ContainerID: "main", RelativePath: rel, DesiredCPUSet: target, State: containerLifecycleResolved}}}}
			handoff, err := p.reclassifyAdmissionDeferredLeaves(context.Background(), in, reclaim, e, nil)
			allowed := name == "active-snb" || name == "active-snb-with-default-share" || name == "shared-with-active-snb" || name == "same-package-transient" || name == "steady-control" || name == "named-transient-overlap" || name == "named-snb-transient"
			if allowed {
				if err != nil || len(handoff) != 0 || !e.AdmissionSourceCPUSetByRel[rel].Equals(target) {
					t.Fatalf("legal pure shrink rejected or gained capacity: err=%v handoff=%v repair=%v", err, handoff, e.AdmissionSourceCPUSetByRel)
				}
			} else if name == "growth-not-shrink" || name == "reclaim-not-shrink" {
				if len(e.OccupancyShrinkCPUSetByRel) != 0 || len(e.AdmissionSourceCPUSetByRel) != 0 {
					t.Fatalf("capacity path acquired pure shrink qualification: err=%v repair=%v", err, e.OccupancyShrinkCPUSetByRel)
				}
			} else if err == nil || len(e.OccupancyShrinkCPUSetByRel) != 0 {
				t.Fatalf("invalid owner overlap accepted: err=%v repair=%v", err, e.OccupancyShrinkCPUSetByRel)
			}
			if len(cg.writeOrder) != 0 || !cg.cpus[rel].Equals(current) || !s.GetAllocationInfo("source", "main").AllocationResult.Equals(target) {
				t.Fatal("classification changed physical or logical state")
			}
		})
	}
}

// The classifier is not the oracle: run the real admission planner and writer.
func TestAdmissionOccupancyRepairPhysicalClosure(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"materialized", "ramp-exit", "active-snb", "canonical-active-snb", "canonical-shared-with-active-snb", "canonical-named-shared", "canonical-named-snb", "sidecar", "sidecar-shrink", "nested-sidecar", "nested-repair-growth", "ancestor-failure", "ancestor-growth", "descendant-growth", "incomplete-children", "same-inode-rewrite", "replacement", "read-failure", "nested-main-with-sidecar", "mixed-shrink-growth", "deferred-descendant-growth", "projected-pending", "carved-sibling", "promoted-relocation", "covered-deferred-shrink"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			topo := &machine.CPUTopology{NumCPUs: 12, NumCores: 6, NumSockets: 2, NumNUMANodes: 2, CPUDetails: machine.CPUDetails{}}
			for cpu := 0; cpu < 12; cpu++ {
				topo.CPUDetails[cpu] = machine.CPUTopoInfo{NUMANodeID: cpu / 6, SocketID: cpu / 6, CoreID: cpu / 2}
			}
			all, target, extra, reclaim := topo.CPUDetails.CPUs(), machine.MustParse("2-3"), machine.MustParse("4-5"), machine.MustParse("0-1,6-7")
			current := target.Union(extra)
			s := state.NewCPUPluginState(topo)
			ai := &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: "source", PodNamespace: "default", PodName: "source", ContainerName: "main", OwnerPoolName: "share", QoSLevel: "shared_cores"}, AllocationResult: target.Clone()}
			if name == "active-snb" || name == "canonical-active-snb" {
				ai.RampUp = true
				ai.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0"}
			}
			if err := s.SetAllocationInfo("source", "main", ai); err != nil {
				t.Fatal(err)
			}
			d := model.NewDesiredView()
			d.DesiredReclaimEffective = reclaim
			d.ReclaimEffective = reclaim
			d.DesiredNonReclaimPool = all.Difference(reclaim)
			d.NonReclaimPool = d.DesiredNonReclaimPool.Clone()
			d.ContainerCPUSetByPod["source"] = map[string]machine.CPUSet{"main": target.Clone()}
			d.ContainerCPUSetByPod["pending"] = map[string]machine.CPUSet{"main": extra.Clone()}
			owner, _ := utils.LeafPoolIdentityForAllocation(ai)
			if ai.RampUp {
				d.TransientProtectedNonReclaim = target.Clone()
			} else {
				d.PoolOwners[owner] = model.DesiredPoolOwner{ExpectedCPUSet: target.Clone()}
				d.SharePoolMap["share"] = target.Clone()
			}
			incumbent := model.CPUSetPoolIdentity{Kind: model.CPUSetPoolKindDedicated, PodNamespace: "default", PodName: "pending"}
			d.PoolOwners[incumbent] = model.DesiredPoolOwner{ProofPodUID: "pending", ExpectedCPUSet: extra.Clone()}
			d.Dedicated = extra.Clone()
			if name == "canonical-active-snb" || name == "canonical-shared-with-active-snb" || name == "canonical-named-shared" || name == "canonical-named-snb" {
				s.SetAllowSharedCoresOverlapReclaimedCores(false)
				shareTarget := target
				if name == "canonical-named-shared" || name == "canonical-named-snb" {
					ai.OwnerPoolName = "steady"
					if name == "canonical-named-snb" {
						ai.OwnerPoolName = "source-NUMA0"
						ai.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0", "cpuset_pool": "source"}
					}
					if err := s.SetAllocationInfo("source", "main", ai); err != nil {
						t.Fatal(err)
					}
					if err := s.SetAllocationInfo(ai.OwnerPoolName, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: ai.OwnerPoolName, OwnerPoolName: ai.OwnerPoolName}, AllocationResult: target.Clone()}); err != nil {
						t.Fatal(err)
					}
					shareTarget = extra
				}
				for pool, cpus := range map[string]machine.CPUSet{"share": shareTarget, "reclaim": reclaim} {
					if err := s.SetAllocationInfo(pool, "", &state.AllocationInfo{AllocationMeta: commonstate.AllocationMeta{PodUid: pool, OwnerPoolName: pool}, AllocationResult: cpus.Clone()}); err != nil {
						t.Fatal(err)
					}
				}
				if name == "canonical-shared-with-active-snb" || name == "canonical-named-shared" || name == "canonical-named-snb" {
					active := ai.Clone()
					active.PodUid, active.PodName, active.OwnerPoolName = "active", "active", ""
					active.RampUp = true
					active.Annotations = map[string]string{"numa_binding": "true", "numa_hint": "0"}
					if name == "canonical-named-shared" || name == "canonical-named-snb" {
						active.Annotations["cpuset_pool"] = "named"
					}
					if err := s.SetAllocationInfo(active.PodUid, "main", active); err != nil {
						t.Fatal(err)
					}
				}
				d, _ = utils.BuildCPUSetPartitionView(s, topo, utils.CPUSetPartitionViewOptions{})
				d.ContainerCPUSetByPod["pending"] = map[string]machine.CPUSet{"main": extra.Clone()}
				d.PoolOwners[incumbent] = model.DesiredPoolOwner{ProofPodUID: "pending", ExpectedCPUSet: extra.Clone()}
				d.Dedicated = extra.Clone()
			}
			a := d.ToAppliedView()
			leaf, scope := "primary/podsource/source", "primary/podsource"
			cg := &fakeCgroupClient{existing: map[string]bool{}, cpus: map[string]machine.CPUSet{"primary": d.NonReclaimPool.Clone(), "reclaim": reclaim.Clone(), scope: current.Clone(), leaf: current.Clone(), scope + "/sandbox": current.Clone(), "primary/podpending": extra.Clone()}, children: map[string][]string{"primary": {"podsource", "podpending"}, scope: {"source", "sandbox"}}}
			pods := []*v1.Pod{
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("source")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed, ContainerStatuses: []v1.ContainerStatus{{Name: "main", ContainerID: "containerd://source"}}}},
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("pending")}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, Status: v1.PodStatus{QOSClass: v1.PodQOSGuaranteed}},
			}
			podTarget := target.Clone()
			helperRel := scope + "/helper"
			var helperTarget machine.CPUSet
			switch name {
			case "projected-pending":
				info := ai.Clone()
				info.ContainerName, info.AllocationResult = "helper", machine.MustParse("2,6")
				if err := s.SetAllocationInfo("source", "helper", info); err != nil {
					t.Fatal(err)
				}
				pods[0].Spec.Containers = append(pods[0].Spec.Containers, v1.Container{Name: "helper"})
				d.ContainerCPUSetByPod["source"]["helper"] = info.AllocationResult
			case "carved-sibling", "promoted-relocation", "covered-deferred-shrink":
				old, desired, envelope := machine.MustParse("8"), machine.MustParse("6,8"), machine.MustParse("8")
				helperTarget = old
				switch name {
				case "promoted-relocation":
					old, desired, envelope = machine.MustParse("8-9"), machine.MustParse("8,10"), machine.MustParse("8-10")
					helperTarget = desired
				case "covered-deferred-shrink":
					old, desired, envelope = machine.MustParse("8-9"), machine.MustParse("8"), machine.MustParse("8-9")
					helperTarget = old
				}
				info := ai.Clone()
				info.ContainerName, info.OwnerPoolName, info.AllocationResult = "helper", "helper", desired
				if err := s.SetAllocationInfo("source", "helper", info); err != nil {
					t.Fatal(err)
				}
				pods[0].Spec.Containers = append(pods[0].Spec.Containers, v1.Container{Name: "helper"})
				pods[0].Status.ContainerStatuses = append(pods[0].Status.ContainerStatuses, v1.ContainerStatus{Name: "helper", ContainerID: "containerd://helper"})
				d.ContainerCPUSetByPod["source"]["helper"] = desired
				helperOwner, _ := utils.LeafPoolIdentityForAllocation(info)
				d.PoolOwners[helperOwner] = model.DesiredPoolOwner{ExpectedCPUSet: desired}
				a.PoolProjection.CPUSetByIdentity[helperOwner] = envelope
				identity := pluginFakeIdentity(helperRel)
				a.RelProofByRel[helperRel] = model.CgroupRelProof{Device: identity.Device, Inode: identity.Inode, CPUSet: old}
				cg.cpus[helperRel] = old
				cg.children[scope] = append(cg.children[scope], "helper")
				cg.cpus[scope] = current.Union(envelope)
				cg.cpus[scope+"/sandbox"] = cg.cpus[scope].Clone()
				podTarget = target.Union(helperTarget)
				if name == "covered-deferred-shrink" {
					d.ContainerCPUSetByPod["source"]["peer"] = machine.MustParse("9")
					pods[0].Spec.Containers = append(pods[0].Spec.Containers, v1.Container{Name: "peer"})
					pods[0].Status.ContainerStatuses = append(pods[0].Status.ContainerStatuses, v1.ContainerStatus{Name: "peer", ContainerID: "containerd://peer"})
					cg.cpus[scope+"/peer"] = machine.MustParse("9")
					cg.children[scope] = append(cg.children[scope], "peer")
				}
			}
			if name == "sidecar" || name == "sidecar-shrink" || name == "nested-sidecar" || name == "nested-main-with-sidecar" || name == "mixed-shrink-growth" || name == "deferred-descendant-growth" {
				helper := machine.MustParse("8-9")
				podTarget = podTarget.Union(helper)
				cg.cpus[scope] = current.Union(helper)
				cg.cpus[scope+"/sandbox"] = current.Union(helper)
				cg.cpus[scope+"/helper"] = helper.Clone()
				if name == "nested-sidecar" {
					cg.cpus[scope+"/helper/sub"] = helper.Clone()
					cg.children[scope+"/helper"] = []string{"sub"}
				}
				cg.children[scope] = append(cg.children[scope], "helper")
				d.ContainerCPUSetByPod["source"]["helper"] = helper.Clone()
				d.PoolOwners[model.CPUSetPoolIdentity{Kind: model.CPUSetPoolKindShare, Name: "helper"}] = model.DesiredPoolOwner{ExpectedCPUSet: helper.Clone()}
				if name == "sidecar-shrink" {
					helperInfo := ai.Clone()
					helperInfo.ContainerName = "helper"
					helperInfo.OwnerPoolName = "helper"
					helperInfo.AllocationResult = helper.Clone()
					if err := s.SetAllocationInfo("source", "helper", helperInfo); err != nil {
						t.Fatal(err)
					}
					cg.cpus[scope+"/helper"] = helper.Union(extra)
				}
				pods[0].Spec.Containers = append(pods[0].Spec.Containers, v1.Container{Name: "helper"})
				pods[0].Status.ContainerStatuses = append(pods[0].Status.ContainerStatuses, v1.ContainerStatus{Name: "helper", ContainerID: "containerd://helper"})
			}
			if name == "nested-repair-growth" {
				cg.cpus[leaf+"/sub"] = extra.Clone()
				cg.children[leaf] = []string{"sub"}
			}
			if name == "nested-main-with-sidecar" {
				helperInfo := ai.Clone()
				helperInfo.ContainerName, helperInfo.OwnerPoolName = "helper", "helper"
				helperInfo.AllocationResult = machine.MustParse("8-9")
				if err := s.SetAllocationInfo("source", "helper", helperInfo); err != nil {
					t.Fatal(err)
				}
				oldLeaf := leaf
				leaf = scope + "/wrapper/source"
				cg.cpus[leaf] = cg.cpus[oldLeaf]
				delete(cg.cpus, oldLeaf)
				cg.cpus[scope+"/wrapper"] = current.Clone()
				cg.children[scope] = []string{"wrapper", "sandbox", "helper"}
				cg.children[scope+"/wrapper"] = []string{"source"}
			}
			if name == "mixed-shrink-growth" || name == "deferred-descendant-growth" {
				helperOld, helperNew := machine.MustParse("8-9"), machine.MustParse("10-11")
				helperInfo := ai.Clone()
				helperInfo.ContainerName, helperInfo.OwnerPoolName = "helper", "helper"
				helperInfo.AllocationResult = helperOld.Union(helperNew)
				if err := s.SetAllocationInfo("source", "helper", helperInfo); err != nil {
					t.Fatal(err)
				}
				d.ContainerCPUSetByPod["source"]["helper"] = helperInfo.AllocationResult.Clone()
				helperOwner, _ := utils.LeafPoolIdentityForAllocation(helperInfo)
				d.PoolOwners[helperOwner] = model.DesiredPoolOwner{ExpectedCPUSet: helperInfo.AllocationResult.Clone()}
				a.PoolProjection.CPUSetByIdentity[helperOwner] = helperInfo.AllocationResult.Clone()
				identity := pluginFakeIdentity(scope + "/helper")
				a.RelProofByRel[scope+"/helper"] = model.CgroupRelProof{Device: identity.Device, Inode: identity.Inode, CPUSet: helperOld.Clone()}
				// Only repair must close synchronously; independent growth stays deferred.
				podTarget = target.Union(helperOld)
				cg.children[scope+"/helper"] = []string{"sub"}
				cg.cpus[scope+"/helper/sub"] = helperOld.Clone()
				if name == "deferred-descendant-growth" {
					cg.cpus[scope+"/helper/sub"] = machine.MustParse("8")
				}
			}
			for rel := range cg.cpus {
				cg.existing[rel] = true
			}
			id := pluginFakeIdentity(leaf)
			if name == "ramp-exit" || name == "replacement" {
				if name == "replacement" {
					id.Inode++
				}
				a.RelProofByRel[leaf] = model.CgroupRelProof{Device: id.Device, Inode: id.Inode, CPUSet: current.Clone()}
			}
			before := model.CloneCPUSetMap(cg.cpus)
			sentinel := errors.New("occupancy boundary failure")
			if name == "ancestor-failure" {
				cg.writeCPUHook = func(rel string, count int) error {
					if rel == scope && count == 1 {
						return sentinel
					}
					return nil
				}
			}
			if name == "ancestor-growth" {
				cg.cpus[scope] = extra.Clone()
				cg.cpus[leaf] = current.Clone()
			}
			if name == "descendant-growth" {
				cg.cpus[scope+"/sandbox"] = extra.Clone()
			}
			if name == "incomplete-children" {
				cg.listChildrenHook = func(_ context.Context, rel string) ([]string, error) {
					if rel == scope {
						return []string{"source"}, sentinel
					}
					return cg.children[rel], nil
				}
			}
			if name == "same-inode-rewrite" {
				cg.readEntryHook = func(rel string, count int) error {
					if rel == leaf && count == 1 {
						cg.cpus[leaf] = extra.Clone()
					}
					return nil
				}
			}
			if name == "read-failure" {
				cg.readEntryHook = func(rel string, count int) error {
					if rel == leaf {
						return sentinel
					}
					return nil
				}
			}
			p := &CPUSetTopologyPlugin{cfg: bulkheadconfig.BulkheadConfiguration{BulkheadPrimaryRelPath: "primary", BulkheadReclaimRelPaths: []string{"reclaim"}, BulkheadReclaimNumaPrefixes: []string{"reclaim/numa-"}}, cgroup: cg, resolveContainerRel: func(uid, cid string) (string, error) {
				if name == "nested-main-with-sidecar" && uid == "source" && cid == "source" {
					return leaf, nil
				}
				return fmt.Sprintf("primary/pod%s/%s", uid, cid), nil
			}}
			in := api.HandlerContext{CPUSetAdjustmentHandlerCtx: cpusetutil.CPUSetAdjustmentHandlerCtx{State: s, Mode: cpusetutil.CPUSetAdjustmentModeAdmission, Topology: topo, MetaServer: &metaserver.MetaServer{MetaAgent: &agent.MetaAgent{PodFetcher: &metapod.PodFetcherStub{PodList: pods}}}}, DesiredView: d, AppliedView: a, ProjectPendingToDesiredNonReclaim: true}
			var result api.TopologyResult
			err := p.runNormalAdjustment(context.Background(), in, func(got api.TopologyResult) { result = got })
			switch name {
			case "same-inode-rewrite", "replacement", "read-failure", "ancestor-growth", "descendant-growth", "nested-repair-growth", "incomplete-children", "deferred-descendant-growth":
				if err == nil || result.AppliedView != nil || len(cg.writeOrder) != 0 {
					t.Fatalf("invalid occupancy accepted: err=%v writes=%v result=%+v", err, cg.writeOrder, result)
				}
				if name == "read-failure" && !errors.Is(err, sentinel) {
					t.Fatalf("lost read error: %v", err)
				}
				if name == "same-inode-rewrite" {
					// The external writer finishes and the next retry must compile
					// from its fresh occupancy, not replay the rejected plan.
					cg.readEntryHook = nil
					cg.cpus[leaf] = current.Clone()
					in.Mode = cpusetutil.CPUSetAdjustmentModeRetry
					err = p.runNormalAdjustment(context.Background(), in, func(got api.TopologyResult) { result = got })
					if err != nil || result.AppliedView == nil || !cg.cpus[leaf].Equals(target) ||
						!result.AppliedView.RelProofByRel[leaf].CPUSet.Equals(target) {
						t.Fatalf("fresh full retry did not repair leaf: err=%v result=%+v mask=%s", err, result, cg.cpus[leaf])
					}
					if !cg.cpus["reclaim"].Equals(reclaim) {
						t.Fatal("retry changed reclaim capacity")
					}
					// Full Retry retains the shared primary envelope for Pod/sandbox;
					// this is not the tighter admission-transfer ancestor contract.
					return
				}
				return
			case "ancestor-failure":
				if !errors.Is(err, sentinel) || result.AppliedView != nil {
					t.Fatalf("failed repair published: err=%v result=%+v", err, result)
				}
				for rel, want := range before {
					if !cg.cpus[rel].Equals(want) {
						t.Fatalf("rollback %s=%s want %s", rel, cg.cpus[rel], want)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !helperTarget.IsEmpty() && !cg.cpus[helperRel].Equals(helperTarget) {
				t.Fatalf("helper mask = %s, want %s", cg.cpus[helperRel].String(), helperTarget.String())
			}
			if result.AppliedView == nil || !cg.cpus[leaf].Equals(target) || !cg.cpus[scope].Equals(podTarget) || !cg.cpus[scope+"/sandbox"].Equals(podTarget) {
				t.Fatalf("repair not physically closed: result=%+v masks=%v", result, cg.cpus)
			}
			if name == "sidecar" || name == "sidecar-shrink" || name == "nested-sidecar" || name == "nested-main-with-sidecar" || name == "mixed-shrink-growth" || name == "deferred-descendant-growth" {
				if !cg.cpus[scope+"/helper"].Equals(machine.MustParse("8-9")) {
					t.Fatal("sibling exact target was replaced by Pod union")
				}
			}
			if name == "nested-sidecar" && !cg.cpus[scope+"/helper/sub"].Equals(machine.MustParse("8-9")) {
				t.Fatal("nested sibling inherited the wrong Pod target")
			}
			if name == "nested-main-with-sidecar" && !cg.cpus[scope+"/wrapper"].Equals(target) {
				t.Fatal("intermediate wrapper gained sibling CPUs")
			}
			if name == "mixed-shrink-growth" {
				if !result.ParentSafe || result.Converged || !cg.cpus[scope+"/helper/sub"].Equals(machine.MustParse("8-9")) {
					t.Fatalf("deferred growth contract lost: %+v", result)
				}
			}
			if !cg.cpus["reclaim"].Equals(reclaim) || !cg.cpus["primary/podpending"].Equals(extra) {
				t.Fatal("unrelated capacity changed")
			}
			if _, kept := cg.pruned[leaf]; !kept {
				t.Fatal("prune lost the verified leaf by resolving its identity again")
			}
			if name == "nested-sidecar" {
				if _, kept := cg.pruned[scope+"/helper/sub"]; !kept {
					t.Fatal("prune dropped observed descendant")
				}
			}
			if name == "canonical-active-snb" || name == "canonical-shared-with-active-snb" || name == "canonical-named-shared" || name == "canonical-named-snb" {
				in.AppliedView = result.AppliedView
				err = p.runNormalAdjustment(context.Background(), in, func(got api.TopologyResult) { result = got })
				if err != nil || result.AppliedView == nil || !cg.cpus[leaf].Equals(target) ||
					!cg.cpus["reclaim"].Equals(reclaim) || !cg.cpus["primary/podpending"].Equals(extra) {
					t.Fatalf("unchanged cohort required owner exit to converge: err=%v result=%+v masks=%v", err, result, cg.cpus)
				}
			}
			if !result.AppliedView.RelProofByRel[leaf].CPUSet.Equals(target) {
				t.Fatal("final leaf readback proof missing")
			}
		})
	}
}
