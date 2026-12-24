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
	"math"
	"os"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func TestSystemPressurePoliciesReclaimedExpression(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesReclaimedExpression(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesReclaimedExpression(t *testing.T) {
	mockey.PatchConvey("reclaimed expressions control their own decision", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		for _, tt := range []struct {
			name, full, reclaimed                   string
			psi, watermark, wantFull, wantReclaimed bool
			reads                                   int
		}{
			{name: "disabled", full: "disabled", reclaimed: "disabled", psi: true, watermark: true},
			{name: "watermark only", full: "disabled", reclaimed: "system-watermark", psi: true, watermark: true, wantReclaimed: true},
			{name: "full watermark only", full: "system-watermark", reclaimed: "disabled", watermark: true, wantFull: true},
			{name: "both watermark", full: "system-watermark", reclaimed: "system-watermark", watermark: true, wantFull: true, wantReclaimed: true},
			{name: "full watermark miss", full: "system-watermark", reclaimed: "system-watermark"},
			{name: "full OR watermark", full: "workload-mem-psi || system-watermark", reclaimed: "disabled", watermark: true, wantFull: true, reads: 1},
			{name: "full AND both", full: "workload-mem-psi && system-watermark", reclaimed: "disabled", psi: true, watermark: true, wantFull: true, reads: 4},
			{name: "full AND missing watermark", full: "workload-mem-psi && system-watermark", reclaimed: "disabled", psi: true, reads: 4},
			{name: "OR PSI", full: "disabled", reclaimed: "workload-mem-psi || system-watermark", psi: true, wantReclaimed: true, reads: 4},
			{name: "OR watermark", full: "disabled", reclaimed: "workload-mem-psi || system-watermark", watermark: true, wantReclaimed: true, reads: 1},
			{name: "AND missing", full: "disabled", reclaimed: "workload-mem-psi && system-watermark", psi: true, reads: 4},
			{name: "AND both", full: "disabled", reclaimed: "(workload-mem-psi && system-watermark)", psi: true, watermark: true, wantReclaimed: true, reads: 4},
			{name: "invalid reclaimed isolated", full: "workload-mem-psi", reclaimed: "workload-mem-psi &&", psi: true, watermark: true, wantFull: true, reads: 4},
			{name: "invalid full isolated", full: "workload-mem-psi &&", reclaimed: "system-watermark", watermark: true, wantReclaimed: true},
			{name: "full does not bypass disabled reclaim", full: "workload-mem-psi", reclaimed: "disabled", psi: true, wantFull: true, reads: 4},
			{name: "shared PSI sampled once", full: "workload-mem-psi", reclaimed: "workload-mem-psi || workload-mem-psi", psi: true, wantFull: true, wantReclaimed: true, reads: 4},
		} {
			t.Run(tt.name, func(t *testing.T) {
				p, _, _ := newSystemDecisionTest(t)
				h := newPSITestHarness(p)
				p.memPressureDuration = 0
				conf := p.dynamicConfig.GetDynamicConfiguration()
				conf.SystemEvictionPolicy = exprPtr(tt.full)
				conf.SystemReclaimedEvictionPolicy = exprPtr(tt.reclaimed)
				conf.SystemFreeMemoryThresholdMinimum = 10
				if tt.watermark {
					setWatermarkTestSample(p, 0, 100, 0)
				}
				h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
					snap := h.rootCounters[path]
					if tt.psi {
						snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
					}
					snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
					h.rootCounters[path] = snap
					return snap, nil
				}
				// Prime root & leaf baselines so the measured cycle checks exact single-round reads.
				p.detectSystemPressures(context.Background())
				h.advance()
				p.detectSystemPressures(context.Background())
				h.advance()
				h.rootReads, h.leafReads = 0, 0
				p.detectSystemPressures(context.Background())
				require.Equal(t, tt.wantFull, p.evictionTriggered)
				require.Equal(t, tt.wantReclaimed, p.reclaimedEvictionTriggered)
				require.Equal(t, tt.reads, h.rootReads+h.leafReads)
			})
		}
	})
}

func TestSystemWatermarkPressureThreshold(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemWatermarkPressureThreshold(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemWatermarkPressureThreshold(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		free, minimum, scale float64
		want                 bool
	}{
		{name: "minimum below", free: 9, minimum: 10, want: true},
		{name: "minimum equal", free: 10, minimum: 10},
		{name: "minimum above", free: 11, minimum: 10},
		{name: "scaled below", free: 19, minimum: 10, scale: 2000, want: true},
		{name: "scaled equal", free: 20, minimum: 10, scale: 2000},
		{name: "scaled above", free: 21, minimum: 10, scale: 2000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, _, _ := newSystemDecisionTest(t)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemFreeMemoryThresholdMinimum = int64(tt.minimum)
			setWatermarkTestSample(p, uint64(tt.free), 100, int64(tt.scale))
			result, err := p.detectSystemWatermarkPressure(conf)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{fullEviction: tt.want, reclaimedEviction: tt.want}, result)
		})
	}
}

func TestSystemWatermarkRejectsInvalidSamples(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemWatermarkRejectsInvalidSamples(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemWatermarkRejectsInvalidSamples(t *testing.T) {
	for _, metricName := range []string{consts.MetricMemFreeSystem, consts.MetricMemTotalSystem, consts.MetricMemScaleFactorSystem} {
		for _, invalid := range []string{"stale", "missing time", "zero time", "epoch", "future", "negative", "nan", "infinite"} {
			t.Run(metricName+"/"+invalid, func(t *testing.T) {
				p, _, mf := newSystemDecisionTest(t)
				conf := p.dynamicConfig.GetDynamicConfiguration()
				conf.SystemEvictionPolicy = exprPtr("system-watermark")
				conf.SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
				conf.SystemFreeMemoryThresholdMinimum = 10
				now := time.Now()
				for name, value := range map[string]float64{
					consts.MetricMemFreeSystem: 0, consts.MetricMemTotalSystem: 100, consts.MetricMemScaleFactorSystem: 0,
				} {
					mf.SetNodeMetric(name, utilmetric.MetricData{Value: value, Time: &now})
				}
				sample, err := mf.GetNodeMetric(metricName)
				require.NoError(t, err)
				switch invalid {
				case "stale":
					at := now.Add(-time.Duration(syncTolerationTurns)*p.syncPeriod - time.Second)
					sample.Time = &at
				case "missing time":
					sample.Time = nil
				case "zero time":
					sample.Time = &time.Time{}
				case "epoch":
					at := time.Unix(0, 0)
					sample.Time = &at
				case "future":
					at := now.Add(time.Minute)
					sample.Time = &at
				case "negative":
					sample.Value = -1
				case "nan":
					sample.Value = math.NaN()
				case "infinite":
					sample.Value = math.Inf(1)
				}
				mf.SetNodeMetric(metricName, sample)
				// Invalid cached entries must not affect the local watermark reader.
				result, err := p.detectSystemWatermarkPressure(conf)
				require.NoError(t, err)
				require.Equal(t, systemPressureResult{}, result)
			})
		}
	}
}

func TestSystemPressurePoliciesKswapdReclaimed(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesKswapdReclaimed(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesKswapdReclaimed(t *testing.T) {
	mockey.PatchConvey("reclaimed policy can use kswapd without full eviction", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		for _, full := range []string{"disabled", "system-kswapd-steal"} {
			p, _, _ := newSystemDecisionTest(t)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemEvictionPolicy = exprPtr(full)
			conf.SystemReclaimedEvictionPolicy = exprPtr("system-kswapd-steal")
			start := time.Now().Add(-2 * time.Second)
			setKswapdTestSample(p, 0, start)
			p.detectSystemPressures(context.Background())
			next := start.Add(time.Second)
			setKswapdTestSample(p, 1000, next)
			p.detectSystemPressures(context.Background())
			require.Equal(t, full != "disabled", p.evictionTriggered)
			require.True(t, p.reclaimedEvictionTriggered, "a shared detector samples once; a duplicate read would be a repeated sample")
		}
	})
}

func TestSystemPressurePoliciesSourceMigration(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesSourceMigration(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesSourceMigration(t *testing.T) {
	for _, source := range []string{"workload-mem-psi", "system-kswapd-steal"} {
		t.Run(source, func(t *testing.T) {
			p, root, _ := newSystemDecisionTest(t)
			old := p.dynamicConfig.GetDynamicConfiguration()
			old.SystemEvictionPolicy = exprPtr(source)
			old.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			p.refreshDetectionConfig(old)
			start := time.Now().Add(-time.Second)
			p.workloadPSIStates = map[string]workloadPSIState{root: {since: start}}
			p.kswapdStealPreviousCycleTime = start
			p.kswapdStealRateExceedStartTime = &start
			next := syntax.DeepCopy(old).(*dynamic.Configuration)
			next.SystemEvictionPolicy = exprPtr("disabled")
			next.SystemReclaimedEvictionPolicy = exprPtr(source)
			p.refreshDetectionConfig(next)
			if source == "workload-mem-psi" {
				require.Equal(t, start, p.workloadPSIStates[root].since)
			} else {
				require.Equal(t, start, p.kswapdStealPreviousCycleTime)
				require.Equal(t, &start, p.kswapdStealRateExceedStartTime)
			}
			removed := syntax.DeepCopy(next).(*dynamic.Configuration)
			removed.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			p.refreshDetectionConfig(removed)
			if source == "workload-mem-psi" {
				require.Empty(t, p.workloadPSIStates)
			} else {
				require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
				require.Nil(t, p.kswapdStealRateExceedStartTime)
			}
		})
	}
}

func TestSystemPressurePoliciesSamplingHealth(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesSamplingHealth(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesSamplingHealth(t *testing.T) {
	mockey.PatchConvey("only referenced samples affect health and reliable PSI roots survive partial errors", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		for _, kind := range []string{"disabled", "unreferenced watermark", "partial PSI"} {
			t.Run(kind, func(t *testing.T) {
				p, root, _ := newSystemDecisionTest(t)
				h := newPSITestHarness(p)
				p.memPressureDuration = 0
				conf := p.dynamicConfig.GetDynamicConfiguration()
				conf.SystemEvictionPolicy = exprPtr("workload-mem-psi")
				conf.SystemReclaimedEvictionPolicy = exprPtr("workload-mem-psi")
				p.metaServer.MetricsFetcher = metric.NewFakeMetricsFetcher(nil)
				if kind == "disabled" {
					conf.SystemEvictionPolicy = exprPtr("disabled")
					conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
				}
				badRoot := root + "-missing"
				if kind == "partial PSI" {
					p.workloadPaths = append(p.workloadPaths, badRoot)
				}
				h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
					if path == badRoot || kind == "disabled" {
						return cgroupMemorySnapshot{}, os.ErrNotExist
					}
					snap := h.rootCounters[path]
					snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
					snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
					h.rootCounters[path] = snap
					return snap, nil
				}
				p.detectSystemPressures(context.Background())
				h.advance()
				p.detectSystemPressures(context.Background())
				h.advance()
				p.detectSystemPressures(context.Background())
				require.Equal(t, kind != "disabled", p.evictionTriggered)
				require.Equal(t, kind != "disabled", p.reclaimedEvictionTriggered)
				ready := general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready
				require.Equal(t, kind != "partial PSI", ready)
				if kind == "disabled" {
					require.Zero(t, h.rootReads+h.leafReads)
				}
			})
		}
	})
}

func TestSystemPressurePoliciesReclaimedPublicationDuringSampling(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesReclaimedPublicationDuringSampling(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesReclaimedPublicationDuringSampling(t *testing.T) {
	mockey.PatchConvey("a reclaimed policy publication invalidates the old sample", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, _, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		p.memPressureDuration = 0
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("disabled")
		conf.SystemReclaimedEvictionPolicy = exprPtr("workload-mem-psi")
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemReclaimedEvictionPolicy = exprPtr("disabled")
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			p.dynamicConfig.SetDynamicConfiguration(next)
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			h.rootCounters[path] = snap
			return snap, nil
		}
		p.detectSystemPressures(context.Background())
		require.False(t, p.evictionTriggered)
		require.False(t, p.reclaimedEvictionTriggered)
		require.True(t, p.detectionTime.IsZero())
		require.Empty(t, p.workloadPSIStates)
	})
}

func TestSystemPressurePoliciesPSIStages(t *testing.T) {
	t.Parallel()
	p, _, root, h := newPSITestWithHarness(t)
	cfg := p.effectiveWorkloadPSIConfig()
	p.workloadPSIStates = map[string]workloadPSIState{}
	info, err := os.Stat(root)
	require.NoError(t, err)
	group := psiGroup(root)
	g := gatedRootContext{info: info, domain: workloadDomainHost}
	seedLeafBaseline(p, root, info, h, group)
	start := h.now
	for _, tt := range []struct {
		elapsed time.Duration
		want    systemPressureResult
	}{
		{elapsed: 10 * time.Second, want: systemPressureResult{}},
		{elapsed: 15 * time.Second, want: systemPressureResult{reclaimedEviction: true}},
		{elapsed: 45 * time.Second, want: systemPressureResult{fullEviction: true, reclaimedEviction: true}},
	} {
		h.now = start.Add(tt.elapsed)
		result, err := p.evaluateWorkloadPSI(context.Background(), root, g, group, h.now, cfg)
		require.NoError(t, err)
		require.Equal(t, tt.want, result)
	}
}

func TestSystemPressurePoliciesReclaimedHookRoundTrip(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"workload-mem-psi", "system-kswapd-steal"} {
		source := source
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			meta := makeMetaServer()
			manager := &systemPolicyHookManager{}
			meta.ConfigurationManager = manager
			p := NewSystemPressureEvictionPlugin(nil, nil, meta, nil, conf).(*SystemPressureEvictionPlugin)
			old := conf.GetDynamicConfiguration()
			old.EnableSystemLevelEviction = true
			old.SystemEvictionPolicy = exprPtr("disabled")
			old.SystemReclaimedEvictionPolicy = exprPtr(source)
			p.detectionConfig = old
			start := time.Now()
			p.workloadPSIStates = map[string]workloadPSIState{"root": {since: start}}
			p.kswapdStealPreviousCycleTime = start
			p.kswapdStealRateExceedStartTime = &start
			p.reclaimedEvictionTriggered = true
			p.detectionTime = start
			next := syntax.DeepCopy(old).(*dynamic.Configuration)
			next.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			require.NoError(t, manager.hooks[0](context.Background(), old, next))
			require.NoError(t, manager.hooks[0](context.Background(), next, old))
			require.False(t, p.reclaimedEvictionTriggered)
			require.True(t, p.detectionTime.IsZero())
			if source == "workload-mem-psi" {
				require.Empty(t, p.workloadPSIStates)
			} else {
				require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
				require.Nil(t, p.kswapdStealRateExceedStartTime)
			}
		})
	}
}

func TestSystemPressurePoliciesUnavailablePSI(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesUnavailablePSI(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesUnavailablePSI(t *testing.T) {
	mockey.PatchConvey("unsupported PSI is false without weakening AND", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		for _, tt := range []struct {
			expr string
			want bool
		}{
			{expr: "workload-mem-psi && system-watermark"},
			{expr: "workload-mem-psi || system-watermark", want: true},
		} {
			p, _, _ := newSystemDecisionTest(t)
			h := newPSITestHarness(p)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemEvictionPolicy = exprPtr("disabled")
			conf.SystemReclaimedEvictionPolicy = exprPtr(tt.expr)
			conf.SystemFreeMemoryThresholdMinimum = 10
			setWatermarkTestSample(p, 0, 100, 0)
			h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
				t.Fatal("unsupported PSI must not be read")
				return cgroupMemorySnapshot{}, nil
			}
			p.detectSystemPressures(context.Background())
			require.False(t, p.evictionTriggered)
			require.Equal(t, tt.want, p.reclaimedEvictionTriggered)
		}
	})
}

func TestSystemPressurePoliciesReclaimedPublicationDuringSelection(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesReclaimedPublicationDuringSelection(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesReclaimedPublicationDuringSelection(t *testing.T) {
	mockey.PatchConvey("reclaimed selection cannot outlive its policy", t, func() {
		p, _, _ := newSystemDecisionTest(t)
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("disabled")
		conf.SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
		conf.SystemEvictionRankingMetrics = []string{"native.qos.pod"}
		p.refreshDetectionConfig(conf)
		p.detectionTime = time.Now()
		p.reclaimedEvictionTriggered = true
		calls := 0
		mockey.Mock((*EvictionHelper).selectTopNPodsToEvictByMetrics).To(func(_ *EvictionHelper, pods []*v1.Pod, _ uint64, _ int, _ int, _ []string, selected map[string]*v1.Pod) {
			calls++
			selected[string(pods[0].UID)] = pods[0]
			next := syntax.DeepCopy(conf).(*dynamic.Configuration)
			next.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			p.dynamicConfig.SetDynamicConfiguration(next)
		}).Build()
		resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{
			ActivePods: []*v1.Pod{psiPod("p")}, TopN: 1,
		})
		require.NoError(t, err)
		require.Equal(t, 1, calls)
		require.Empty(t, resp.TargetPods)
		require.True(t, p.lastEvictionTime.IsZero())
	})
}

func TestSystemPressurePoliciesReclaimedCorrection(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressurePoliciesReclaimedCorrection(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressurePoliciesReclaimedCorrection(t *testing.T) {
	mockey.PatchConvey("invalid reclaimed policy is cached and can be corrected without interrupting shared PSI", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, root, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		p.memPressureDuration = 0
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemReclaimedEvictionPolicy = exprPtr("workload-mem-psi &&")
		// Prime root & leaf baselines.
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		require.True(t, p.evictionTriggered)
		require.False(t, p.reclaimedEvictionTriggered)
		require.Error(t, p.reclaimedPolicy.err)
		parseErr := p.reclaimedPolicy.err
		since := p.workloadPSIStates[root].since
		p.refreshDetectionConfig(conf)
		require.Same(t, parseErr, p.reclaimedPolicy.err)
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemReclaimedEvictionPolicy = exprPtr("workload-mem-psi")
		p.dynamicConfig.SetDynamicConfiguration(next)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.NoError(t, p.reclaimedPolicy.err)
		require.True(t, p.evictionTriggered)
		require.True(t, p.reclaimedEvictionTriggered)
		require.Equal(t, since, p.workloadPSIStates[root].since)
	})
}

func TestSystemPressureDisabledMarksHealthzReady(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDisabledMarksHealthzReady(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDisabledMarksHealthzReady(t *testing.T) {
	general.UnregisterHealthCheck(EvictionPluginNameSystemMemoryPressure)
	general.RegisterHeartbeatCheck(EvictionPluginNameSystemMemoryPressure, time.Minute, general.HealthzCheckStateNotReady, 0)
	t.Cleanup(func() { general.UnregisterHealthCheck(EvictionPluginNameSystemMemoryPressure) })

	p, _, _ := newPSITest(t)
	conf := dynamic.NewConfiguration()
	conf.EnableSystemLevelEviction = false
	p.dynamicConfig.SetDynamicConfiguration(conf)

	require.False(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
	p.detectSystemPressures(context.Background())
	require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
}
