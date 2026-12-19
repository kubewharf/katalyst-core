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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/reporter"
	cpuresource "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/cpu"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/server"
	advisortypes "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/timemonitor"
)

// This topology-equivalent checkpoint has a full binding share on NUMA0,
// reclaim on NUMA1, a saturated default share on NUMA2 and exclusive NUMA3.
func TestCleanupPreservesReclaimAcrossBindingAndExclusiveScopes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		batch, rampUp bool
	}{
		{name: "RemovePod"},
		{name: "residual cleanup", batch: true},
		{name: "ramp-up", rampUp: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topology, err := machine.GenerateDummyCPUTopology(96, 2, 4)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithoutInitialization(topology, t.TempDir())
			require.NoError(t, err)
			p.config.reservedCPUs = machine.NewCPUSet()
			p.config.enableCPUAdvisor = true
			p.advisor.advisorClient = &advisorPoolTestClient{}
			p.advisor.advisorMonitor, err = timemonitor.NewTimeMonitor("cleanup", time.Second, time.Minute, time.Minute, "unhealthy", &metrics.DummyMetrics{}, 1, false)
			require.NoError(t, err)
			dyn := p.config.dynamicConfig.GetDynamicConfiguration()
			dyn.EnableReclaim = true
			dyn.FillDefaultSharePoolWithNonReclaimCPUs = false
			require.NoError(t, p.state.SetAllowSharedCoresOverlapReclaimedCores(false, false))
			require.NoError(t, p.state.SetDisableDedicatedCoresOverlapReclaimedCores(false, false))
			numa0 := topology.CPUDetails.CPUsInNUMANodes(0)
			numa1 := topology.CPUDetails.CPUsInNUMANodes(1)
			numa2 := topology.CPUDetails.CPUsInNUMANodes(2)
			numa3 := topology.CPUDetails.CPUsInNUMANodes(3)
			snb1 := machine.NewCPUSet(12, 13, 60, 61)
			entries := state.PodEntries{
				commonstate.PoolNameReserve: {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameReserve, machine.NewCPUSet())},
				commonstate.PoolNameReclaim: {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameReclaim, numa1.Difference(snb1))},
				commonstate.PoolNameShare:   {"": compatibilityPoolEntry(t, topology, commonstate.PoolNameShare, numa2)},
				"share-NUMA0":               {"": compatibilityPoolEntry(t, topology, "share-NUMA0", numa0)},
				"share-NUMA1":               {"": compatibilityPoolEntry(t, topology, "share-NUMA1", snb1)},
			}
			member := func(uid, pool, qos string, cpus machine.CPUSet, request float64, annotations map[string]string) *state.AllocationInfo {
				ai := compatibilityPoolEntry(t, topology, pool, cpus)
				ai.AllocationMeta = commonstate.AllocationMeta{PodUid: uid, PodName: uid, ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN.String(), OwnerPoolName: pool, QoSLevel: qos, Annotations: annotations}
				ai.RequestQuantity = request
				return ai
			}
			for _, name := range []string{"share-NUMA0", "share-NUMA1"} {
				entries[name][""].QoSLevel = apiconsts.PodAnnotationQoSLevelSharedCores
				entries[name][""].Annotations = map[string]string{"numa_binding": "true"}
			}
			entries["snb0"] = state.ContainerEntries{"main": member("snb0", "share-NUMA0", apiconsts.PodAnnotationQoSLevelSharedCores, numa0, 1, map[string]string{"numa_binding": "true", "numa_hint": "0"})}
			entries["snb1"] = state.ContainerEntries{"main": member("snb1", "share-NUMA1", apiconsts.PodAnnotationQoSLevelSharedCores, snb1, 13.334, map[string]string{"numa_binding": "true", "numa_hint": "1"})}
			entries["exclusive"] = state.ContainerEntries{"main": member("exclusive", "dedicated", apiconsts.PodAnnotationQoSLevelDedicatedCores, numa3, 1, map[string]string{"numa_binding": "true", "numa_exclusive": "true"})}
			for _, uid := range []string{"default", "retired"} {
				entries[uid] = state.ContainerEntries{"main": member(uid, commonstate.PoolNameShare, apiconsts.PodAnnotationQoSLevelSharedCores, numa2, 1, nil)}
			}
			ms, err := generateMachineStateFromPodEntries(topology, entries, p.state.GetMachineState())
			require.NoError(t, err)
			require.NoError(t, p.state.Commit(state.StateUpdate{PodEntries: entries, MachineState: ms}, state.CommitOptions{Persist: true}))
			before := p.state.GetRevision()
			if tc.batch {
				p.residualHitMap = map[string]int64{"retired": int64(maxResidualTime / stateCheckPeriod)}
				var pods []*v1.Pod
				for _, uid := range []string{"snb0", "snb1", "default", "exclusive"} {
					pods = append(pods, &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)}})
				}
				err = p.clearResidualStateAfterPodList(context.Background(), pods)
			} else {
				_, err = p.RemovePod(context.Background(), &pluginapi.RemovePodRequest{PodUid: "retired"})
			}
			require.NoError(t, err)
			require.Equal(t, before+1, p.state.GetRevision())
			got := p.state.GetPodEntries()
			require.NotContains(t, got, "retired")
			reclaim := reclaimPoolCPUSet(got)
			require.NoError(t, assertCoreAligned(reclaim, topology))
			for _, n := range []int{0, 1, 2} {
				require.False(t, reclaim.Intersection(topology.CPUDetails.CPUsInNUMANodes(n)).IsEmpty(), "NUMA %d reclaim missing: %s", n, reclaim)
			}
			require.True(t, reclaim.Intersection(numa3).IsEmpty(), "exclusive scope must not be borrowed by global share")
			for _, uid := range []string{"snb0", "snb1", "default"} {
				require.False(t, got[uid]["main"].AllocationResult.IsEmpty())
				require.True(t, got[uid]["main"].AllocationResult.Intersection(reclaim).IsEmpty())
				require.Equal(t, entries[uid]["main"].RequestQuantity, got[uid]["main"].RequestQuantity)
			}
			require.True(t, got["exclusive"]["main"].AllocationResult.Equals(numa3))
			req, _, err := p.createGetAdviceRequestAtRevision()
			require.NoError(t, err)
			require.NotContains(t, req.Entries, "retired")
			conf := p.config.conf
			conf.GenericSysAdvisorConfiguration.StateFileDirectory = t.TempDir()
			conf.MetaServerConfiguration.CheckpointManagerDir = t.TempDir()
			conf.RestrictRefPolicy = nil
			conf.IsolationDisabled = true
			conf.ProvisionPolicies = map[configapi.QoSRegionType][]advisortypes.CPUProvisionPolicyName{
				configapi.QoSRegionTypeShare:     {advisortypes.CPUProvisionPolicyRama, advisortypes.CPUProvisionPolicyCanonical},
				configapi.QoSRegionTypeDedicated: {advisortypes.CPUProvisionPolicyRama, advisortypes.CPUProvisionPolicyCanonical},
			}
			conf.HeadroomPolicies = map[configapi.QoSRegionType][]advisortypes.CPUHeadroomPolicyName{configapi.QoSRegionTypeShare: {advisortypes.CPUHeadroomPolicyNone}, configapi.QoSRegionTypeDedicated: {advisortypes.CPUHeadroomPolicyNone}}
			p.config.dynamicConfig = conf.DynamicAgentConfiguration
			p.advisor.featureGateManager = featuregatenegotiation.NewFeatureGateManager(conf)
			dyn = conf.GetDynamicConfiguration()
			dyn.EnableReclaim = true
			dyn.AllowSharedCoresOverlapReclaimedCores = false
			dyn.DisableDedicatedCoresOverlapReclaimedCores = false
			dyn.ReservedResourceForAllocate[v1.ResourceCPU] = resource.MustParse("6")
			dyn.BulkheadConfig.Enable = true
			dyn.BulkheadConfig.EnableBulkheadCpusetTopology = false
			fetcher := &pod.PodFetcherStub{}
			p.meta.metaServer.MetaAgent.PodFetcher = fetcher
			mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
			p.meta.metaServer.MetaAgent.MetricsFetcher = mf
			require.NoError(t, p.meta.metaServer.SetServiceProfilingManager(spd.NewDummyServiceProfilingManager(nil)))
			cache, err := metacache.NewMetaCacheImp(conf, metricspool.DummyMetricsEmitterPool{}, mf)
			require.NoError(t, err)
			advisor := cpuresource.NewCPUResourceAdvisor(conf, nil, cache, p.meta.metaServer, metrics.DummyMetrics{})
			srv, err := server.NewCPUServer(conf, &reporter.DummyHeadroomResourceManager{}, cache, p.meta.metaServer, advisor, metrics.DummyMetrics{})
			require.NoError(t, err)
			p.advisor.advisorClient = &lifecycleAdvisorClient{server: srv}
			// The admitted metadata is ahead of the local Pod cache for the first round.
			for _, uid := range []string{"snb0", "snb1", "default", "exclusive"} {
				ai := got[uid]["main"]
				ann := ai.Annotations
				if ann == nil {
					ann = map[string]string{}
				}
				ann[apiconsts.PodAnnotationQoSLevelKey] = ai.QoSLevel
				if uid == "snb1" {
					ann[apiconsts.PodAnnotationCPUEnhancementCPUSet] = "share"
				}
				if uid != "default" {
					fetcher.PodList = append(fetcher.PodList, &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: "default", Annotations: ann}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: *resource.NewMilliQuantity(int64(ai.RequestQuantity*1000), resource.DecimalSI)}}}}}})
				}
			}
			advice := func() {
				t.Helper()
				implemented, err := p.getAdviceFromAdvisor(context.Background())
				require.True(t, implemented)
				require.NoError(t, err)
				updated := p.state.GetPodEntries()
				require.NotContains(t, updated, "retired")
				require.NoError(t, validateRequiredReclaimPool(updated))
				for _, n := range []int{0, 1, 2} {
					require.False(t, reclaimPoolCPUSet(updated).Intersection(topology.CPUDetails.CPUsInNUMANodes(n)).IsEmpty(), "Advice lost NUMA %d reclaim", n)
				}
			}
			for round := 0; round < 3; round++ {
				advice()
			}
			// Exercise both steady admission and the legacy shared ramp-up lifecycle.
			dyn.DisableSharedCoresRampUp = !tc.rampUp
			p.config.podAnnotationKeptKeys = append(p.config.podAnnotationKeptKeys, apiconsts.PodAnnotationQoSLevelKey, apiconsts.PodAnnotationCPUEnhancementCPUSet, apiconsts.PodAnnotationMemoryEnhancementNumaBinding, apiconsts.PodAnnotationMemoryEnhancementNumaExclusive)
			for _, next := range []struct {
				uid, qos, pool string
				binding        bool
			}{
				{uid: "next-shared", qos: apiconsts.PodAnnotationQoSLevelSharedCores},
				{uid: "next-named", qos: apiconsts.PodAnnotationQoSLevelSharedCores, pool: "pool-b"},
				{uid: "next-reclaimed", qos: apiconsts.PodAnnotationQoSLevelReclaimedCores},
				{uid: "next-snb", qos: apiconsts.PodAnnotationQoSLevelSharedCores, binding: true},
				{uid: "next-dnb", qos: apiconsts.PodAnnotationQoSLevelDedicatedCores, binding: true},
				{uid: "next-system", qos: apiconsts.PodAnnotationQoSLevelSystemCores},
			} {
				ann := map[string]string{apiconsts.PodAnnotationQoSLevelKey: next.qos}
				if next.pool != "" {
					ann[apiconsts.PodAnnotationCPUEnhancementCPUSet] = next.pool
				}
				if next.binding {
					ann[apiconsts.PodAnnotationMemoryEnhancementNumaBinding] = "true"
					ann[apiconsts.PodAnnotationMemoryEnhancementNumaExclusive] = "false"
				}
				fetcher.PodList = append(fetcher.PodList, &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(next.uid), Name: next.uid, Namespace: "default", Annotations: ann}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")}}}}}, Status: v1.PodStatus{Phase: v1.PodPending}})
				request := &pluginapi.ResourceRequest{PodUid: next.uid, PodName: next.uid, PodNamespace: "default", ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN, ResourceName: string(v1.ResourceCPU), ResourceRequests: map[string]float64{string(v1.ResourceCPU): 2}, Annotations: ann, Labels: map[string]string{apiconsts.PodAnnotationQoSLevelKey: next.qos}}
				if next.binding {
					request.Hint = &pluginapi.TopologyHint{Nodes: []uint64{0}, Preferred: true}
				}
				_, err = p.GetTopologyHints(context.Background(), request)
				require.NoError(t, err)
				_, err = p.Allocate(context.Background(), request)
				require.NoError(t, err, "admit %s", next.uid)
				admitted := p.state.GetAllocationInfo(next.uid, "main")
				require.NotNil(t, admitted)
				if tc.rampUp && next.qos == apiconsts.PodAnnotationQoSLevelSharedCores {
					require.True(t, admitted.RampUp, "must exercise ramp-up for %s", next.uid)
				}
				for round := 0; round < 3; round++ {
					advice()
					if next.binding {
						ai := p.state.GetAllocationInfo(next.uid, "main")
						require.False(t, ai.AllocationResult.IsEmpty())
						require.True(t, ai.AllocationResult.Difference(numa0).IsEmpty(), "advice moved %s away from hint NUMA0: %s", next.uid, ai.AllocationResult)
						require.Equal(t, "0", ai.Annotations["numa_hint"])
					}
				}
			}
			if tc.rampUp {
				p.config.transitionPeriod = 0
				_, err := p.GetResourcesAllocation(context.Background(), &pluginapi.GetResourcesAllocationRequest{})
				require.NoError(t, err)
				for _, uid := range []string{"next-shared", "next-named", "next-snb"} {
					require.False(t, p.state.GetAllocationInfo(uid, "main").RampUp, "ramp-up must finish for %s", uid)
				}
				for round := 0; round < 3; round++ {
					advice()
				}
			}
		})
	}
}
