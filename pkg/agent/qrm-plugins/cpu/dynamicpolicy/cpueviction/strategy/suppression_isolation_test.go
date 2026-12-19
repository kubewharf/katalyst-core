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

package strategy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	evictionapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	qrmstate "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/config"
	pkgconsts "github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

func suppressionIsolationFixture(t *testing.T) (*CPUPressureSuppression, *v1.Pod) {
	t.Helper()
	topology, err := machine.GenerateDummyCPUTopologyWithoutSMT(4, 1, 2)
	require.NoError(t, err)
	s, err := makeState(topology)
	require.NoError(t, err)
	pool := machine.NewCPUSet(0, 1, 2, 3)
	require.NoError(t, s.SetPodEntries(qrmstate.PodEntries{
		commonstate.PoolNameReclaim: {"": {
			AllocationMeta:   commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
			AllocationResult: pool,
		}},
	}, false))
	conf := config.NewConfiguration()
	conf.GetDynamicConfiguration().EnableSuppressionEviction = true
	conf.GetDynamicConfiguration().MaxSuppressionToleranceRate = 1
	conf.GetDynamicConfiguration().MinSuppressionToleranceDuration = time.Minute
	fetcher := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{}).(*metric.FakeMetricsFetcher)
	now := time.Now()
	for _, path := range []string{"complete", "numa-0"} {
		fetcher.SetCgroupMetric(path, pkgconsts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: 0, Time: &now})
		fetcher.SetCgroupMetric(path, pkgconsts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: 1000, Time: &now})
		fetcher.SetCgroupMetric(path, pkgconsts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: 1000, Time: &now})
	}
	p := &CPUPressureSuppression{
		conf: conf, state: s, metaServer: makeMetaServer(fetcher, topology),
		reclaimRelativeRootCgroupPaths:            []string{"complete"},
		numaBindingReclaimRelativeRootCgroupPaths: map[int][]string{0: {"numa-0"}},
		existingRelativeCgroupPaths:               func(paths ...string) []string { return paths },
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("bound-pod"), Name: "bound-pod", Annotations: map[string]string{
			apiconsts.PodAnnotationQoSLevelKey:       apiconsts.PodAnnotationQoSLevelReclaimedCores,
			apiconsts.PodAnnotationNUMABindResultKey: "0",
		}},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("20")},
		}}}},
	}
	p.lastToleranceTime.Store(native.GenerateUniqObjectNameKey(pod), now.Add(-time.Hour))
	return p, pod
}

func TestSuppressionIncompleteNonNUMAMetricsKeepsActualNUMAPass(t *testing.T) {
	t.Parallel()
	p, pod := suppressionIsolationFixture(t)
	p.reclaimRelativeRootCgroupPaths = []string{"complete", "missing-sibling"}
	unbound := pod.DeepCopy()
	unbound.UID = "unbound-pod"
	unbound.Name = "unbound-pod"
	delete(unbound.Annotations, apiconsts.PodAnnotationNUMABindResultKey)
	p.lastToleranceTime.Store(native.GenerateUniqObjectNameKey(unbound), time.Now().Add(-time.Hour))
	resp, err := p.GetEvictPods(context.Background(), &evictionapi.GetEvictPodsRequest{ActivePods: []*v1.Pod{pod, unbound}})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.EvictPods, 1, "incomplete sibling metrics must not authorize a partial non-NUMA decision")
	require.Equal(t, pod.UID, resp.EvictPods[0].Pod.UID)
}

func TestSuppressionIncompleteNUMADomainKeepsOtherDecisions(t *testing.T) {
	t.Parallel()
	p, pod := suppressionIsolationFixture(t)
	p.numaBindingReclaimRelativeRootCgroupPaths[1] = []string{"missing-numa-sibling"}
	other := pod.DeepCopy()
	other.UID, other.Name = "other-numa-pod", "other-numa-pod"
	other.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = "1"
	p.lastToleranceTime.Store(native.GenerateUniqObjectNameKey(other), time.Now().Add(-time.Hour))
	resp, err := p.GetEvictPods(context.Background(), &evictionapi.GetEvictPodsRequest{ActivePods: []*v1.Pod{pod, other}})
	require.NoError(t, err)
	require.Len(t, resp.EvictPods, 1)
	require.Equal(t, pod.UID, resp.EvictPods[0].Pod.UID)
}

func TestSuppressionCompleteNonNUMADomainStillEvicts(t *testing.T) {
	t.Parallel()
	p, pod := suppressionIsolationFixture(t)
	delete(pod.Annotations, apiconsts.PodAnnotationNUMABindResultKey)
	p.numaBindingReclaimRelativeRootCgroupPaths = nil
	resp, err := p.GetEvictPods(context.Background(), &evictionapi.GetEvictPodsRequest{ActivePods: []*v1.Pod{pod}})
	require.NoError(t, err)
	require.Len(t, resp.EvictPods, 1)
	require.Equal(t, pod.UID, resp.EvictPods[0].Pod.UID)
}

type suppressionSnapshotProbe struct {
	qrmstate.ReadonlyState
	allocation    qrmstate.AllocationStateSnapshot
	separateReads int
	snapshotReads int
}

func (s *suppressionSnapshotProbe) GetPodEntries() qrmstate.PodEntries {
	s.separateReads++
	return s.ReadonlyState.GetPodEntries()
}

func (s *suppressionSnapshotProbe) GetMachineState() qrmstate.NUMANodeMap {
	s.separateReads++
	return s.ReadonlyState.GetMachineState()
}

func (s *suppressionSnapshotProbe) GetAllowSharedCoresOverlapReclaimedCores() bool {
	s.separateReads++
	return s.ReadonlyState.GetAllowSharedCoresOverlapReclaimedCores()
}

func (s *suppressionSnapshotProbe) GetDisableDedicatedCoresOverlapReclaimedCores() bool {
	s.separateReads++
	return s.ReadonlyState.GetDisableDedicatedCoresOverlapReclaimedCores()
}

func (s *suppressionSnapshotProbe) GetAllocationStateSnapshot() (qrmstate.AllocationStateSnapshot, uint64) {
	s.snapshotReads++
	return s.allocation, 1
}

func TestSuppressionReadsOneAllocationGeneration(t *testing.T) {
	t.Parallel()
	p, pod := suppressionIsolationFixture(t)
	entries, machineState, _ := p.state.GetAdvisorStateSnapshot()
	probe := &suppressionSnapshotProbe{ReadonlyState: p.state, allocation: qrmstate.AllocationStateSnapshot{
		PodEntries: entries, MachineState: machineState,
		AllowSharedCoresOverlapReclaimedCores:      false,
		DisableDedicatedCoresOverlapReclaimedCores: true,
	}}
	p.state = probe
	resp, err := p.GetEvictPods(context.Background(), &evictionapi.GetEvictPodsRequest{ActivePods: []*v1.Pod{pod}})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 1, probe.snapshotReads)
	require.Zero(t, probe.separateReads, "pool, topology and overlap must come from the same generation")
}
