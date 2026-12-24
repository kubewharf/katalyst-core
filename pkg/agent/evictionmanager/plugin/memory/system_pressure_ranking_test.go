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

package memory

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

type rankingPodTargets map[string]types.PodMetricTarget

func (targets rankingPodTargets) GetPodMetricTargets(context.Context) ([]types.PodMetricTarget, error) {
	result := make([]types.PodMetricTarget, 0, len(targets))
	for _, target := range targets {
		result = append(result, target)
	}
	return result, nil
}

func (targets rankingPodTargets) ResolvePodMetricTarget(_ context.Context, p *v1.Pod) (types.PodMetricTarget, bool, error) {
	target, handled := targets[string(p.UID)]
	return target, handled, nil
}

type rankingPodFetcher struct {
	pod.PodFetcher
	rankingPodTargets
}

func (f rankingPodFetcher) ResolvePodMetricTarget(ctx context.Context, p *v1.Pod) (types.PodMetricTarget, bool, error) {
	target, handled, err := f.rankingPodTargets.ResolvePodMetricTarget(ctx, p)
	if handled && target.CgroupPath == "" {
		return types.PodMetricTarget{}, true, fmt.Errorf("invalid whole-Pod mapping")
	}
	return target, handled, err
}

type changingRankingFetcher struct {
	rankingPodFetcher
	calls int
}

func (f *changingRankingFetcher) ResolvePodMetricTarget(ctx context.Context, p *v1.Pod) (types.PodMetricTarget, bool, error) {
	f.calls++
	target, handled, err := f.rankingPodFetcher.ResolvePodMetricTarget(ctx, p)
	if f.calls > 1 {
		target.MappingRevision++
	}
	return target, handled, err
}

func TestSystemPressureRankingRechecksSelectedMapping(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	conf.SystemPressureUseWholePodRanking = true
	conf.SystemPressureCoolDownPeriod = 0
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = nil
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	victim := nativeQoSTestPod("victim", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
	provider := &changingRankingFetcher{rankingPodFetcher: rankingPodFetcher{PodFetcher: &pod.PodFetcherStub{}, rankingPodTargets: rankingPodTargets{string(victim.UID): {Pod: victim, CgroupPath: "/victim", MappingRevision: 1}}}}
	p.metaServer.PodFetcher = provider
	p.detectionConfig = conf.GetDynamicConfiguration()
	p.detectionTime = time.Now()
	p.evictionTriggered = true
	resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{victim}, TopN: 1})
	require.NoError(t, err)
	require.Empty(t, resp.TargetPods, "ranking must discard a mapping replaced before selection completes")
}

func TestSystemPressureRankingRejectsInvalidWholePodMapping(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"invalid with healthy", "all invalid", "ordinary missing metric", "whole-Pod missing metric", "mapping recovery"} {
		scenario := scenario
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			conf.SystemPressureUseWholePodRanking = true
			conf.SystemPressureCoolDownPeriod = 0
			conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
			conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = []string{consts.MetricMemUsageContainer}
			p, err := makeSystemPressureEvictionPlugin(conf)
			require.NoError(t, err)
			f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			unknown := nativeQoSTestPod("unknown", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
			healthy := nativeQoSTestPod("healthy", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
			targets := rankingPodTargets{string(unknown.UID): {Pod: unknown, MappingRevision: 1}}
			if scenario == "ordinary missing metric" {
				delete(targets, string(unknown.UID))
			}
			if scenario == "whole-Pod missing metric" {
				targets[string(unknown.UID)] = types.PodMetricTarget{Pod: unknown, CgroupPath: "/unknown", MappingRevision: 1}
			}
			provider := rankingPodFetcher{PodFetcher: &pod.PodFetcherStub{}, rankingPodTargets: targets}
			p.metaServer.PodFetcher = provider
			f.SetPodMetricTargetProvider(provider)
			now := time.Now()
			f.SetContainerMetric(string(healthy.UID), healthy.Spec.Containers[0].Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: 100, Time: &now})
			p.detectionConfig = conf.GetDynamicConfiguration()
			p.detectionTime = now
			p.evictionTriggered = true
			active := []*v1.Pod{unknown, healthy}
			if scenario == "all invalid" {
				active = []*v1.Pod{unknown}
			}
			resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: active, TopN: 1})
			require.NoError(t, err)
			if scenario == "all invalid" {
				require.Empty(t, resp.TargetPods)
				return
			}
			require.Len(t, resp.TargetPods, 1)
			want := healthy
			if scenario == "ordinary missing metric" || scenario == "whole-Pod missing metric" {
				// Only invalid mappings are excluded; resource-sampling failures
				// retain the existing missing-metric ranking behavior.
				want = unknown
			}
			require.Equal(t, want.UID, resp.TargetPods[0].UID)
			require.Equal(t, []*v1.Pod{unknown, healthy}, active)
			if scenario == "mapping recovery" {
				targets[string(unknown.UID)] = types.PodMetricTarget{Pod: unknown, CgroupPath: "/unknown", MappingRevision: 2}
				resp, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: active, TopN: 1})
				require.NoError(t, err)
				require.Len(t, resp.TargetPods, 1)
				require.Equal(t, unknown.UID, resp.TargetPods[0].UID)
			}
		})
	}
}

func TestSystemPressureRankingIgnoresNUMAResidency(t *testing.T) {
	t.Parallel()
	for _, wholeWorkload := range []bool{false, true} {
		wholeWorkload := wholeWorkload
		for _, reclaimed := range []bool{false, true} {
			reclaimed := reclaimed
			for _, withNUMAMetrics := range []bool{false, true} {
				withNUMAMetrics := withNUMAMetrics
				name := "containers"
				if wholeWorkload {
					name = "whole-workload"
				}
				if reclaimed {
					name += "/reclaimed"
				} else {
					name += "/full"
				}
				if withNUMAMetrics {
					name += "/conflicting-numa-metrics"
				} else {
					name += "/no-numa-metrics"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					conf := makeConf()
					conf.SystemPressureUseWholePodRanking = true
					conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
					conf.GetDynamicConfiguration().NumaVictimMinimumUtilizationThreshold = 1
					p, err := makeSystemPressureEvictionPlugin(conf)
					require.NoError(t, err)
					f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
					targets := rankingPodTargets{}
					if wholeWorkload {
						f.SetPodMetricTargetProvider(targets)
					}
					now := time.Now()
					if withNUMAMetrics {
						f.SetNumaMetric(0, consts.MetricMemTotalNuma, utilmetric.MetricData{Value: 1000, Time: &now})
					}
					qos := apiconsts.PodAnnotationQoSLevelSharedCores
					if reclaimed {
						qos = apiconsts.PodAnnotationQoSLevelReclaimedCores
					}
					low := nativeQoSTestPod("numa-largest", qos, v1.PodQOSBurstable, 120)
					high := nativeQoSTestPod("system-largest", qos, v1.PodQOSBurstable, 120)
					for _, sample := range []struct {
						pod         *v1.Pod
						usage, numa float64
					}{{low, 20, 80}, {high, 100, 1}} {
						sample := sample
						if wholeWorkload {
							target := types.PodMetricTarget{Pod: sample.pod, CgroupPath: "/" + sample.pod.Name, MappingRevision: 1}
							targets[string(sample.pod.UID)] = target
							f.RegisterExternalMetric(func(store *utilmetric.MetricStore) {
								data := utilmetric.PodMetricData{
									CgroupPath: target.CgroupPath, MappingRevision: target.MappingRevision,
									Metrics: map[string]utilmetric.MetricData{consts.MetricMemUsageCgroup: {Value: sample.usage, Time: &now}},
								}
								if withNUMAMetrics {
									data.NumaMetrics = map[int]map[string]utilmetric.MetricData{0: {consts.MetricsMemTotalPerNumaCgroup: {Value: sample.numa, Time: &now}}}
								}
								store.SetPodMetrics(string(sample.pod.UID), data)
							})
						} else {
							sample.pod.Spec.Containers = append(sample.pod.Spec.Containers, v1.Container{Name: "sidecar", Resources: sample.pod.Spec.Containers[0].Resources})
							for _, c := range sample.pod.Spec.Containers {
								f.SetContainerMetric(string(sample.pod.UID), c.Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: sample.usage / 2, Time: &now})
								if withNUMAMetrics {
									f.SetContainerNumaMetric(string(sample.pod.UID), c.Name, 0, consts.MetricsMemTotalPerNumaContainer, utilmetric.MetricData{Value: sample.numa / 2, Time: &now})
								}
							}
						}
					}
					f.Run(context.Background())
					p.detectionConfig = conf.GetDynamicConfiguration()
					p.detectionTime = now
					p.evictionTriggered = !reclaimed
					p.reclaimedEvictionTriggered = reclaimed
					resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{low, high}, TopN: 1})
					require.NoError(t, err)
					require.Len(t, resp.TargetPods, 1)
					require.Equal(t, high.Name, resp.TargetPods[0].Name)
				})
			}
		}
	}
}

func TestSystemPressureWholePodRankingSwitch(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	mockey.PatchConvey("whole-Pod ranking is opt-in", t, func() {
		zoneinfo := []machine.NormalZoneInfo{{Node: 0, Free: 100}, {Node: 1, Free: 10}}
		reads := 0
		mockey.Mock(machine.GetNormalZoneInfo).To(func(string) []machine.NormalZoneInfo {
			reads++
			return zoneinfo
		}).Build()
		for _, enabled := range []bool{false, true} {
			for _, reclaimed := range []bool{false, true} {
				for _, mode := range []string{"numa available", "zoneinfo unavailable", "no eligible numa victims"} {
					if mode == "zoneinfo unavailable" {
						zoneinfo = nil
					} else {
						zoneinfo = []machine.NormalZoneInfo{{Node: 0, Free: 100}, {Node: 1, Free: 10}}
					}
					conf := makeConf()
					conf.SystemPressureUseWholePodRanking = enabled
					conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
					conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = []string{consts.MetricMemUsageContainer}
					conf.GetDynamicConfiguration().NumaVictimMinimumUtilizationThreshold = 0.01
					if mode == "no eligible numa victims" {
						conf.GetDynamicConfiguration().NumaVictimMinimumUtilizationThreshold = 1
					}
					p, err := makeSystemPressureEvictionPlugin(conf)
					require.NoError(t, err)
					require.Equal(t, enabled, p.useWholePodRanking)
					f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
					now := time.Now()
					f.SetNumaMetric(1, consts.MetricMemTotalNuma, utilmetric.MetricData{Value: 1000, Time: &now})
					qos := apiconsts.PodAnnotationQoSLevelSharedCores
					if reclaimed {
						qos = apiconsts.PodAnnotationQoSLevelReclaimedCores
					}
					local := nativeQoSTestPod("numa-largest", qos, v1.PodQOSBurstable, 120)
					whole := nativeQoSTestPod("system-largest", qos, v1.PodQOSBurstable, 120)
					for _, sample := range []struct {
						pod         *v1.Pod
						usage, numa float64
					}{{local, 20, 80}, {whole, 100, 1}} {
						uid, name := string(sample.pod.UID), sample.pod.Spec.Containers[0].Name
						f.SetContainerMetric(uid, name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: sample.usage, Time: &now})
						f.SetContainerNumaMetric(uid, name, 1, consts.MetricsMemTotalPerNumaContainer, utilmetric.MetricData{Value: sample.numa, Time: &now})
						f.SetContainerNumaMetric(uid, name, 1, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: sample.numa, Time: &now})
					}
					p.detectionConfig = conf.GetDynamicConfiguration()
					p.detectionTime = now
					p.evictionTriggered, p.reclaimedEvictionTriggered = !reclaimed, reclaimed
					before := reads
					resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{local, whole}, TopN: 1})
					require.NoError(t, err)
					if enabled {
						require.Equal(t, before, reads, "whole-Pod selection must not read zoneinfo")
					} else {
						require.Equal(t, before+1, reads)
					}
					if !enabled && mode == "no eligible numa victims" {
						require.Empty(t, resp.TargetPods, "legacy mode does not broaden an empty NUMA candidate set")
						continue
					}
					require.Len(t, resp.TargetPods, 1)
					want := whole
					if !enabled && mode == "numa available" {
						want = local
					}
					require.Equal(t, want.Name, resp.TargetPods[0].Name)
					resp, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{local, whole}, TopN: 1})
					require.NoError(t, err)
					require.Empty(t, resp.TargetPods, "both modes retain the cooldown")
				}
			}
		}
	})
}

func TestNUMAPressureRankingRetainsLocalScope(t *testing.T) {
	t.Parallel()
	for _, reclaimed := range []bool{false, true} {
		reclaimed := reclaimed
		name := "full"
		if reclaimed {
			name = "reclaimed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			conf.GetDynamicConfiguration().EnableNumaLevelEviction = true
			conf.GetDynamicConfiguration().NumaVictimMinimumUtilizationThreshold = 0.01
			p, err := makeNumaPressureEvictionPlugin(conf)
			require.NoError(t, err)
			p.isUnderNumaPressure = true
			action := actionEviction
			qos := apiconsts.PodAnnotationQoSLevelSharedCores
			if reclaimed {
				action = actionReclaimedEviction
				qos = apiconsts.PodAnnotationQoSLevelReclaimedCores
			}
			p.numaActionMap = map[int]int{0: action}
			now := time.Now()
			f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			f.SetNumaMetric(0, consts.MetricMemTotalNuma, utilmetric.MetricData{Value: 1000, Time: &now})
			local := nativeQoSTestPod("numa-largest", qos, v1.PodQOSBurstable, 120)
			other := nativeQoSTestPod("system-largest", qos, v1.PodQOSBurstable, 120)
			for _, sample := range []struct {
				pod         *v1.Pod
				usage, numa float64
			}{{local, 20, 80}, {other, 100, 1}} {
				f.SetContainerMetric(string(sample.pod.UID), sample.pod.Spec.Containers[0].Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: sample.usage, Time: &now})
				f.SetContainerNumaMetric(string(sample.pod.UID), sample.pod.Spec.Containers[0].Name, 0, consts.MetricsMemTotalPerNumaContainer, utilmetric.MetricData{Value: sample.numa, Time: &now})
			}
			resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{local, other}, TopN: 1})
			require.NoError(t, err)
			require.Len(t, resp.TargetPods, 1)
			require.Equal(t, local.Name, resp.TargetPods[0].Name)
		})
	}
}

func TestSystemPressureRankingWithCPUTopology(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	conf.GetDynamicConfiguration().NumaVictimMinimumUtilizationThreshold = 1
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	topology, err := machine.GenerateDummyCPUTopology(16, 1, 2)
	require.NoError(t, err)
	p.metaServer.KatalystMachineInfo = &machine.KatalystMachineInfo{CPUTopology: topology}
	now := time.Now()
	p.detectionConfig = conf.GetDynamicConfiguration()
	p.detectionTime = now
	p.evictionTriggered = true
	candidate := nativeQoSTestPod("system-only", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
	f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	f.SetContainerMetric(string(candidate.UID), candidate.Spec.Containers[0].Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: 100, Time: &now})
	resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{candidate}, TopN: 1})
	require.NoError(t, err)
	require.Len(t, resp.TargetPods, 1)
	require.Equal(t, candidate.Name, resp.TargetPods[0].Name)
}

func TestSystemPressureRankingPreservesReclaimedFilter(t *testing.T) {
	t.Parallel()
	for _, reclaimed := range []bool{false, true} {
		reclaimed := reclaimed
		name := "full"
		if reclaimed {
			name = "reclaimed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
			conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = []string{consts.MetricMemUsageContainer}
			p, err := makeSystemPressureEvictionPlugin(conf)
			require.NoError(t, err)
			now := time.Now()
			shared := nativeQoSTestPod("shared", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
			be := nativeQoSTestPod("reclaimed", apiconsts.PodAnnotationQoSLevelReclaimedCores, v1.PodQOSBurstable, 120)
			f := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			f.SetContainerMetric(string(shared.UID), shared.Spec.Containers[0].Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: 100, Time: &now})
			f.SetContainerMetric(string(be.UID), be.Spec.Containers[0].Name, consts.MetricMemUsageContainer, utilmetric.MetricData{Value: 20, Time: &now})
			p.detectionConfig = conf.GetDynamicConfiguration()
			p.detectionTime = now
			p.evictionTriggered = !reclaimed
			p.reclaimedEvictionTriggered = reclaimed
			resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{shared, be}, TopN: 1})
			require.NoError(t, err)
			require.Len(t, resp.TargetPods, 1)
			want := shared
			if reclaimed {
				want = be
			}
			require.Equal(t, want.Name, resp.TargetPods[0].Name)
		})
	}
}
