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
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	advisorapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/cpuadvisor"
	qrmutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/reporter"
	cpuresource "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/cpu"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/server"
	advisortypes "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation"
	pkgconsts "github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	metapod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/timemonitor"
)

// The transport is in-process, but metadata ingestion, CPU advice computation,
// response serialization, QRM block placement and revision commit are real.
type lifecycleAdvisorClient struct {
	advisorPoolTestClient
	server advisorapi.CPUAdvisorServer
}

func (c *lifecycleAdvisorClient) GetAdvice(ctx context.Context, req *advisorapi.GetAdviceRequest, _ ...grpc.CallOption) (*advisorapi.GetAdviceResponse, error) {
	return c.server.GetAdvice(ctx, req)
}

// Characterize supported transitions and the remaining cold-start failures.
// Expected admission errors below are not proof that those defects are repaired.
// Canonical provision and fake metrics isolate pool ownership from load tuning.
func TestNamedPoolColdStartAndMixedQoSAdviceLifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, admissionError                 string
		overlap, disableRampUp, fill, warmup bool
		fractionalDedicated                  bool
	}{
		{name: "logical ramp-up"},
		{name: "logical no ramp-up", disableRampUp: true, admissionError: "reclaim numa presence"},
		{name: "overlap ramp-up", overlap: true},
		{name: "fractional dedicated limits", overlap: true, fractionalDedicated: true},
		{name: "overlap no ramp-up", overlap: true, disableRampUp: true},
		{name: "residual ramp-up", fill: true, admissionError: "default share quantity 0"},
		{name: "residual no ramp-up", fill: true, disableRampUp: true, admissionError: "default share quantity 0"},
		{name: "warm logical no ramp-up", disableRampUp: true, warmup: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topology, err := machine.GenerateDummyCPUTopology(96, 2, 4)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithInitialization(topology, t.TempDir())
			require.NoError(t, err)
			conf := p.config.conf
			conf.GenericSysAdvisorConfiguration.StateFileDirectory = t.TempDir()
			conf.MetaServerConfiguration.CheckpointManagerDir = t.TempDir()
			conf.RestrictRefPolicy = nil
			conf.IsolationDisabled = true
			conf.ProvisionPolicies = map[configapi.QoSRegionType][]advisortypes.CPUProvisionPolicyName{
				configapi.QoSRegionTypeShare:     {advisortypes.CPUProvisionPolicyCanonical},
				configapi.QoSRegionTypeDedicated: {advisortypes.CPUProvisionPolicyCanonical},
			}
			conf.HeadroomPolicies = map[configapi.QoSRegionType][]advisortypes.CPUHeadroomPolicyName{
				configapi.QoSRegionTypeShare:     {advisortypes.CPUHeadroomPolicyNone},
				configapi.QoSRegionTypeDedicated: {advisortypes.CPUHeadroomPolicyNone},
			}
			p.config.dynamicConfig = conf.DynamicAgentConfiguration
			p.advisor.featureGateManager = featuregatenegotiation.NewFeatureGateManager(conf)
			dyn := conf.GetDynamicConfiguration()
			dyn.EnableReclaim = true
			dyn.AllowSharedCoresOverlapReclaimedCores = tc.overlap
			dyn.DisableDedicatedCoresOverlapReclaimedCores = tc.fill
			dyn.DisableSharedCoresRampUp = tc.disableRampUp
			dyn.FillDefaultSharePoolWithNonReclaimCPUs = tc.fill
			dyn.BulkheadConfig.Enable = true
			dyn.BulkheadConfig.EnableBulkheadCpusetTopology = false
			dyn.EnableRampUpReclaimHardPartition = false
			require.NoError(t, p.state.SetAllowSharedCoresOverlapReclaimedCores(tc.overlap, false))
			p.config.podAnnotationKeptKeys = append(p.config.podAnnotationKeptKeys, apiconsts.PodAnnotationQoSLevelKey, apiconsts.PodAnnotationCPUEnhancementCPUSet, apiconsts.PodAnnotationMemoryEnhancementNumaBinding, apiconsts.PodAnnotationMemoryEnhancementNumaExclusive)
			fetcher := &metapod.PodFetcherStub{}
			p.meta.metaServer.MetaAgent.PodFetcher = fetcher
			mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
			p.meta.metaServer.MetaAgent.MetricsFetcher = mf
			require.NoError(t, p.meta.metaServer.SetServiceProfilingManager(spd.NewDummyServiceProfilingManager(nil)))
			cache, err := metacache.NewMetaCacheImp(conf, metricspool.DummyMetricsEmitterPool{}, mf)
			require.NoError(t, err)
			advisor := cpuresource.NewCPUResourceAdvisor(conf, nil, cache, p.meta.metaServer, metrics.DummyMetrics{})
			cpuServer, err := server.NewCPUServer(conf, &reporter.DummyHeadroomResourceManager{}, cache, p.meta.metaServer, advisor, metrics.DummyMetrics{})
			require.NoError(t, err)
			p.advisor.advisorClient = &lifecycleAdvisorClient{server: cpuServer}
			p.config.enableCPUAdvisor = true
			p.advisor.advisorMonitor, err = timemonitor.NewTimeMonitor("lifecycle", time.Second, time.Minute, time.Minute, "unhealthy", &metrics.DummyMetrics{}, 1, true)
			require.NoError(t, err)

			admit := func(uid, qos, pool string, binding bool) {
				t.Helper()
				annotations := map[string]string{apiconsts.PodAnnotationQoSLevelKey: qos}
				if pool != "" {
					annotations[apiconsts.PodAnnotationCPUEnhancementCPUSet] = pool
				}
				if binding {
					annotations[apiconsts.PodAnnotationMemoryEnhancementNumaBinding] = "true"
					annotations[apiconsts.PodAnnotationMemoryEnhancementNumaExclusive] = "false"
				}
				quantity := 2.0
				if uid == "dedicated-4" {
					quantity = 4
				}
				pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: "default", Annotations: annotations}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: *resource.NewQuantity(int64(quantity), resource.DecimalSI)}}}}}, Status: v1.PodStatus{Phase: v1.PodPending}}
				fetcher.PodList = append(fetcher.PodList, pod)
				req := &pluginapi.ResourceRequest{PodUid: uid, PodName: uid, PodNamespace: "default", ContainerName: "main", ContainerType: pluginapi.ContainerType_MAIN, ResourceName: string(v1.ResourceCPU), ResourceRequests: map[string]float64{string(v1.ResourceCPU): quantity}, Annotations: annotations, Labels: map[string]string{apiconsts.PodAnnotationQoSLevelKey: qos}}
				if binding {
					req.Hint = &pluginapi.TopologyHint{Nodes: []uint64{3}, Preferred: true}
				}
				_, err = p.GetTopologyHints(context.Background(), req)
				require.NoError(t, err, "topology hints %s", uid)
				_, err = p.Allocate(context.Background(), req)
				if uid == "named" && tc.admissionError != "" {
					require.ErrorContains(t, err, tc.admissionError)
					require.NotContains(t, p.state.GetPodEntries(), uid, "failed admission must not leave a candidate")
					return
				}
				require.NoError(t, err, "admit %s qos=%s", uid, qos)
				got := p.state.GetAllocationInfo(uid, "main")
				require.NotNil(t, got)
				require.False(t, got.AllocationResult.IsEmpty(), "admit %s", uid)
			}
			advice := func() {
				t.Helper()
				implemented, err := p.getAdviceFromAdvisor(context.Background())
				require.True(t, implemented)
				require.NoError(t, err)
				require.NoError(t, validateRequiredReclaimPool(p.state.GetPodEntries()))
			}
			if tc.warmup {
				advice()
			}
			admit("named", apiconsts.PodAnnotationQoSLevelSharedCores, "pool-a", false)
			if tc.admissionError != "" {
				return
			}
			advice()
			// Finish ramp-up through the existing public allocation-reporting entry,
			// advancing only the test timestamp instead of waiting for wall-clock time.
			entries := p.state.GetPodEntries()
			entries["named"]["main"].InitTimestamp = time.Now().Add(-time.Hour).Format(qrmutil.QRMTimeFormat)
			require.NoError(t, p.state.SetPodEntries(entries, false))
			_, err = p.GetResourcesAllocation(context.Background(), &pluginapi.GetResourcesAllocationRequest{})
			require.NoError(t, err)
			advice()
			require.Equal(t, "pool-a", p.state.GetAllocationInfo("named", "main").OwnerPoolName)
			for i := 0; i < 3; i++ {
				advice()
			}

			for _, next := range []struct {
				uid, qos, pool string
				binding        bool
			}{
				{uid: "other-named", qos: apiconsts.PodAnnotationQoSLevelSharedCores, pool: "pool-b"},
				{uid: "default", qos: apiconsts.PodAnnotationQoSLevelSharedCores},
				{uid: "reclaimed", qos: apiconsts.PodAnnotationQoSLevelReclaimedCores},
				{uid: "snb", qos: apiconsts.PodAnnotationQoSLevelSharedCores, binding: true},
				{uid: "system", qos: apiconsts.PodAnnotationQoSLevelSystemCores},
				{uid: "dedicated-4", qos: apiconsts.PodAnnotationQoSLevelDedicatedCores, binding: true},
				{uid: "dedicated", qos: apiconsts.PodAnnotationQoSLevelDedicatedCores, binding: true},
			} {
				admit(next.uid, next.qos, next.pool, next.binding)
				if tc.fractionalDedicated && next.uid == "dedicated-4" {
					// Restore a legal multi-container DNB checkpoint: all containers
					// share the Pod's four CPUs, and their requests/limits sum to four.
					pod := fetcher.PodList[len(fetcher.PodList)-1]
					pod.Spec.Containers = nil
					main := p.state.GetAllocationInfo(next.uid, "main")
					entries := p.state.GetPodEntries()
					for i, value := range []string{"2.873", "1.118", "0.009"} {
						name := []string{"main", "side-a", "side-b"}[i]
						quantity := resource.MustParse(value)
						pod.Spec.Containers = append(pod.Spec.Containers, v1.Container{Name: name, Resources: v1.ResourceRequirements{
							Requests: v1.ResourceList{v1.ResourceCPU: quantity}, Limits: v1.ResourceList{v1.ResourceCPU: quantity},
						}})
						allocation := main.Clone()
						allocation.ContainerName = name
						allocation.RequestQuantity = quantity.AsApproximateFloat64()
						allocation.Annotations[apiconsts.PodAnnotationAggregatedRequestsKey] = "{\"cpu\":\"4\"}"
						if i > 0 {
							allocation.ContainerType = pluginapi.ContainerType_SIDECAR.String()
						}
						entries[next.uid][name] = allocation
						require.NoError(t, cache.SetContainerInfo(next.uid, name, &advisortypes.ContainerInfo{
							PodUID: next.uid, ContainerName: name, CPULimit: quantity.AsApproximateFloat64(), CPURequest: quantity.AsApproximateFloat64(),
						}))
						mf.(*metric.FakeMetricsFetcher).SetContainerMetric(next.uid, name, pkgconsts.MetricLoad1MinContainer, utilmetric.MetricData{Value: 8})
					}
					require.NoError(t, p.state.SetPodEntries(entries, false))
					for round := 0; round < 40; round++ {
						advice()
						for _, name := range []string{"main", "side-a", "side-b"} {
							require.Equal(t, 4, p.state.GetAllocationInfo(next.uid, name).AllocationResult.Size())
						}
					}
				}
				if next.uid == "dedicated" {
					implemented, err := p.getAdviceFromAdvisor(context.Background())
					require.True(t, implemented)
					require.NoError(t, err)
					require.Equal(t, 2, p.state.GetAllocationInfo("dedicated", "main").AllocationResult.Size())
					require.NotNil(t, p.state.GetAllocationInfo("named", "main"))
					for i := 0; i < 2; i++ {
						advice()
						require.Equal(t, 2, p.state.GetAllocationInfo("dedicated", "main").AllocationResult.Size())
					}
					admit("after-dnb", apiconsts.PodAnnotationQoSLevelSharedCores, "pool-c", false)
					advice()
					require.Equal(t, 2, p.state.GetAllocationInfo("dedicated", "main").AllocationResult.Size())
					_, err = p.RemovePod(context.Background(), &pluginapi.RemovePodRequest{PodUid: "dedicated"})
					require.NoError(t, err)
					require.Nil(t, p.state.GetAllocationInfo("dedicated", "main"))
					for i := 0; i < 3; i++ {
						advice()
					}
					return
				}
				advice()
			}
		})
	}
}
