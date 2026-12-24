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
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

type systemDecisionMetrics struct {
	metrics.DummyMetrics
	actions []string
}

func (m *systemDecisionMetrics) StoreInt64(name string, _ int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name == metricsNameThresholdMet {
		for _, tag := range tags {
			if tag.Key == metricsTagKeyAction {
				m.actions = append(m.actions, tag.Val)
			}
		}
	}
	return nil
}

type systemSampleMetrics struct {
	metrics.DummyMetrics
	samples map[string]int64
}

func (m *systemSampleMetrics) StoreInt64(name string, value int64, metricType metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name != metricsNameSystemPressureSample {
		return nil
	}
	if metricType != metrics.MetricTypeNameCount {
		return fmt.Errorf("sample metric must be count")
	}
	var source, signal string
	for _, tag := range tags {
		if tag.Key == metricsTagKeySource {
			source = tag.Val
		}
		if tag.Key == metricsTagKeySignal {
			signal = tag.Val
		}
	}
	m.samples[source+"/"+signal] += value
	return nil
}

func TestSystemPressureSampleMetrics(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureSampleMetrics(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureSampleMetrics(t *testing.T) {
	require.Equal(t, "signal", metricsTagKeySignal)
	require.Equal(t, "system_pressure_sample_count", metricsNameSystemPressureSample)
	mockey.PatchConvey("each sampled detector counts both pressure signals and its errors", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		p, _, _ := newPSITest(t)
		emitter := &systemSampleMetrics{samples: make(map[string]int64)}
		p.emitter = emitter
		conf := dynamic.NewConfiguration()
		conf.EnableSystemLevelEviction = true
		conf.SystemEvictionPolicy = exprPtr("system-watermark || system-kswapd-steal || workload-mem-psi")
		conf.SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
		conf.SystemFreeMemoryThresholdMinimum = 10
		p.dynamicConfig.SetDynamicConfiguration(conf)
		setWatermarkTestSample(p, 0, 100, 0)
		setKswapdTestSample(p, 0, time.Now())
		p.detectSystemPressures(context.Background())
		require.Len(t, emitter.samples, 9)
		for _, source := range []string{evictionconfig.SystemEvictionTriggerSystemWatermark, evictionconfig.SystemEvictionTriggerSystemKswapdSteal, evictionconfig.SystemEvictionTriggerWorkloadMemPSI} {
			want := int64(0)
			if source == evictionconfig.SystemEvictionTriggerSystemWatermark {
				want = 1
			}
			require.Equal(t, want, emitter.samples[source+"/full_eviction"])
			require.Equal(t, want, emitter.samples[source+"/reclaimed_eviction"])
			require.Zero(t, emitter.samples[source+"/error"])
		}
		// Repeated hits count sampled rounds, including unchanged pressure.
		p.detectSystemPressures(context.Background())
		require.Equal(t, int64(2), emitter.samples["system-watermark/full_eviction"])
		require.Equal(t, int64(2), emitter.samples["system-watermark/reclaimed_eviction"])
		// A false sample adds zero and preserves the accumulated count.
		setWatermarkTestSample(p, 100, 100, 0)
		p.detectSystemPressures(context.Background())
		require.Equal(t, int64(2), emitter.samples["system-watermark/full_eviction"])
		require.Equal(t, int64(2), emitter.samples["system-watermark/reclaimed_eviction"])
		p.metaServer.MetricsFetcher = metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
		p.readSystemWatermark = func() (systemWatermarkSample, error) { return systemWatermarkSample{}, os.ErrNotExist }
		p.readKswapdSteal = func() (uint64, time.Time, error) { return 0, time.Time{}, os.ErrNotExist }
		p.detectSystemPressures(context.Background())
		require.Equal(t, int64(1), emitter.samples["system-watermark/error"])
		require.Equal(t, int64(1), emitter.samples["system-kswapd-steal/error"])
		require.Zero(t, emitter.samples["workload-mem-psi/error"])
		// Unreferenced detectors and the disabled node do not create samples.
		emitter.samples = make(map[string]int64)
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("system-watermark")
		p.dynamicConfig.SetDynamicConfiguration(next)
		p.detectSystemPressures(context.Background())
		require.Len(t, emitter.samples, 3)
		emitter.samples = make(map[string]int64)
		disabled := syntax.DeepCopy(next).(*dynamic.Configuration)
		disabled.EnableSystemLevelEviction = false
		p.dynamicConfig.SetDynamicConfiguration(disabled)
		p.detectSystemPressures(context.Background())
		require.Empty(t, emitter.samples)
	})
}

func TestSystemPressureSampleMetricsPartialPSI(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureSampleMetricsPartialPSI(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureSampleMetricsPartialPSI(t *testing.T) {
	mockey.PatchConvey("a partial PSI error retains reliable pressure in the sample metrics", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, root, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		p.memPressureDuration = 0
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("workload-mem-psi")
		conf.SystemReclaimedEvictionPolicy = exprPtr("workload-mem-psi")
		p.workloadPaths = append(p.workloadPaths, root+"-missing")
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			if path == root+"-missing" {
				return cgroupMemorySnapshot{}, os.ErrNotExist
			}
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			h.rootCounters[path] = snap
			return snap, nil
		}
		// Prime root & leaf baselines.
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		emitter := &systemSampleMetrics{samples: make(map[string]int64)}
		p.emitter = emitter
		p.detectSystemPressures(context.Background())
		require.Equal(t, map[string]int64{
			"workload-mem-psi/full_eviction":      1,
			"workload-mem-psi/reclaimed_eviction": 1,
			"workload-mem-psi/error":              1,
		}, emitter.samples)
		require.True(t, p.evictionTriggered)
		require.True(t, p.reclaimedEvictionTriggered)
	})
}

func newSystemDecisionTest(t *testing.T) (*SystemPressureEvictionPlugin, string, *metric.FakeMetricsFetcher) {
	t.Helper()
	p, f, root := newPSITest(t)
	general.RegisterHeartbeatCheck(EvictionPluginNameSystemMemoryPressure, time.Minute, general.HealthzCheckStateNotReady, 0)
	t.Cleanup(func() { general.UnregisterHealthCheck(EvictionPluginNameSystemMemoryPressure) })
	for i := 0; i < 3; i++ {
		pod := psiPod(string(rune('a' + i)))
		f.targets = append(f.targets, metrictypes.PodMetricTarget{
			Pod: pod, CgroupPath: filepath.Join(root, pod.Name), MappingRevision: 1,
		})
	}
	conf := dynamic.NewConfiguration()
	conf.EnableSystemLevelEviction = true
	conf.SystemFreeMemoryThresholdMinimum = 0
	conf.SystemKswapdRateThreshold = 10
	conf.SystemKswapdRateExceedDurationThreshold = 0
	p.dynamicConfig.SetDynamicConfiguration(conf)
	mf := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	setWatermarkTestSample(p, 100, 100, 0)
	return p, root, mf
}

func TestSystemPressureDecoupledReclaimedSampling(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledReclaimedSampling(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledReclaimedSampling(t *testing.T) {
	mockey.PatchConvey("PSI reclaim is independent of the full-eviction policy", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		for _, expr := range []string{"disabled", "workload-mem-psi &&", "system-kswapd-steal", "workload-mem-psi && system-kswapd-steal"} {
			t.Run(expr, func(t *testing.T) {
				p, _, _ := newSystemDecisionTest(t)
				h := newPSITestHarness(p)
				p.memPressureDuration = 0
				conf := p.dynamicConfig.GetDynamicConfiguration()
				conf.SystemEvictionPolicy = exprPtr(expr)
				// Prime root & leaf baselines first.
				p.detectSystemPressures(context.Background())
				h.advance()
				p.detectSystemPressures(context.Background())
				h.advance()
				h.rootReads, h.leafReads = 0, 0
				p.detectSystemPressures(context.Background())
				require.True(t, p.reclaimedEvictionTriggered)
				require.False(t, p.evictionTriggered)
				require.Equal(t, 4, h.rootReads+h.leafReads, "sample root and three targets once, even when the expression also references PSI")
				resp, err := p.ThresholdMet(context.Background(), nil)
				require.NoError(t, err)
				require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
			})
		}
	})
}

func TestSystemPressureDecoupledMetrics(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledMetrics(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledMetrics(t *testing.T) {
	mockey.PatchConvey("full eviction does not overwrite reclaimed pressure", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, _, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		p.memPressureDuration = 0
		emitter := &systemDecisionMetrics{}
		p.emitter = emitter
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		emitter.actions = nil
		p.detectSystemPressures(context.Background())
		require.True(t, p.evictionTriggered)
		require.True(t, p.reclaimedEvictionTriggered)
		require.ElementsMatch(t, []string{metricsTagValueActionEviction, metricsTagValueActionReclaimedEviction}, emitter.actions)
	})
}

func TestSystemPressureDecoupledDetectionMatrix(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledDetectionMatrix(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledDetectionMatrix(t *testing.T) {
	mockey.PatchConvey("watermark and kswapd decisions coexist independently", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		for _, tt := range []struct {
			name            string
			full, reclaimed bool
		}{
			{name: "none"},
			{name: "reclaimed", reclaimed: true},
			{name: "full", full: true},
			{name: "both", full: true, reclaimed: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				p, _, _ := newSystemDecisionTest(t)
				conf := p.dynamicConfig.GetDynamicConfiguration()
				conf.SystemEvictionPolicy = exprPtr("system-kswapd-steal")
				conf.SystemFreeMemoryThresholdMinimum = 10
				if tt.reclaimed {
					setWatermarkTestSample(p, 0, 100, 0)
				}
				emitter := &systemDecisionMetrics{}
				p.emitter = emitter
				start := time.Now().Add(-2 * time.Second)
				setKswapdTestSample(p, 0, start)
				p.detectSystemPressures(context.Background())
				emitter.actions = nil
				next := start.Add(time.Second)
				value := float64(0)
				if tt.full {
					value = 1000
				}
				setKswapdTestSample(p, uint64(value), next)
				p.detectSystemPressures(context.Background())
				require.Equal(t, tt.full, p.evictionTriggered)
				require.Equal(t, tt.reclaimed, p.reclaimedEvictionTriggered)
				want := []string{}
				if tt.full {
					want = append(want, metricsTagValueActionEviction)
				}
				if tt.reclaimed {
					want = append(want, metricsTagValueActionReclaimedEviction)
				}
				require.ElementsMatch(t, want, emitter.actions)
			})
		}
	})
}

func TestSystemPressureDecoupledSamplingFailure(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledSamplingFailure(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledSamplingFailure(t *testing.T) {
	mockey.PatchConvey("disabled full eviction still reports real PSI failures", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, _, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("disabled")
		conf.SystemFreeMemoryThresholdMinimum = 200
		h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
			return cgroupMemorySnapshot{}, os.ErrNotExist
		}
		p.detectSystemPressures(context.Background())
		require.False(t, p.evictionTriggered)
		require.True(t, p.reclaimedEvictionTriggered, "watermark survives PSI failure")
		require.False(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
	})
}

func TestSystemPressureDecoupledPolicyTimer(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledPolicyTimer(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledPolicyTimer(t *testing.T) {
	mockey.PatchConvey("publication invalidates decisions but preserves continuous PSI", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, root, _ := newSystemDecisionTest(t)
		h := newPSITestHarness(p)
		conf := p.dynamicConfig.GetDynamicConfiguration()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		state := p.workloadPSIStates[root]
		state.since = h.now.Add(-time.Minute)
		p.workloadPSIStates[root] = state
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("disabled")
		p.dynamicConfig.SetDynamicConfiguration(next)
		resp, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
		require.Equal(t, state.since, p.workloadPSIStates[root].since)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.True(t, p.reclaimedEvictionTriggered)
		require.False(t, p.evictionTriggered)
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("workload-mem-psi")
		p.dynamicConfig.SetDynamicConfiguration(next)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.True(t, p.evictionTriggered)
		require.True(t, p.reclaimedEvictionTriggered)
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		next.EnableSystemLevelEviction = false
		p.dynamicConfig.SetDynamicConfiguration(next)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.False(t, p.evictionTriggered)
		require.False(t, p.reclaimedEvictionTriggered)
		require.Empty(t, p.workloadPSIStates)
	})
}

func TestSystemPressureDecoupledKswapdTimer(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledKswapdTimer(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledKswapdTimer(t *testing.T) {
	for _, tt := range []struct {
		name, before, after string
		preserve            bool
	}{
		{name: "equivalent", before: "system-kswapd-steal", after: "(system-kswapd-steal)", preserve: true},
		{name: "AND to OR", before: "workload-mem-psi && system-kswapd-steal", after: "workload-mem-psi || system-kswapd-steal", preserve: true},
		{name: "removed", before: "system-kswapd-steal", after: "disabled"},
		{name: "invalid", before: "system-kswapd-steal", after: "system-kswapd-steal &&"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, _, _ := newSystemDecisionTest(t)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemEvictionPolicy = exprPtr(tt.before)
			conf.SystemKswapdRateExceedDurationThreshold = 20
			p.refreshDetectionConfig(conf)
			start := time.Now().Add(-20 * time.Second)
			setKswapdTestSample(p, 0, start)
			action, err := p.detectSystemKswapdStealPressure(conf)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{}, action)
			second := start.Add(10 * time.Second)
			setKswapdTestSample(p, 1000, second)
			action, err = p.detectSystemKswapdStealPressure(conf)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{}, action)
			next := syntax.DeepCopy(conf).(*dynamic.Configuration)
			next.SystemEvictionPolicy = exprPtr(tt.after)
			p.dynamicConfig.SetDynamicConfiguration(next)
			p.refreshDetectionConfig(next)
			if !tt.preserve {
				require.Nil(t, p.kswapdStealRateExceedStartTime)
				require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
				return
			}
			require.NotNil(t, p.kswapdStealRateExceedStartTime)
			require.Equal(t, start, *p.kswapdStealRateExceedStartTime)
			third := start.Add(20 * time.Second)
			setKswapdTestSample(p, 2000, third)
			action, err = p.detectSystemKswapdStealPressure(next)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action, "policy rewrites must not restart unchanged kswapd sampling")
		})
	}
}

func TestSystemPressureDecoupledEnableRoundTrip(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	meta := makeMetaServer()
	manager := &systemPolicyHookManager{}
	meta.ConfigurationManager = manager
	p := NewSystemPressureEvictionPlugin(nil, nil, meta, nil, conf).(*SystemPressureEvictionPlugin)
	require.Len(t, manager.hooks, 1)
	old := conf.GetDynamicConfiguration()
	old.EnableSystemLevelEviction = true
	p.detectionConfig = old
	p.detectionTime = time.Now()
	p.evictionTriggered, p.reclaimedEvictionTriggered = true, true
	p.workloadPSIStates = map[string]workloadPSIState{"root": {since: time.Now()}}
	p.kswapdStealPreviousCycleTime = time.Now()
	generation := p.detectionGeneration
	disabled := syntax.DeepCopy(old).(*dynamic.Configuration)
	disabled.EnableSystemLevelEviction = false
	require.NoError(t, manager.hooks[0](context.Background(), old, disabled))
	require.NoError(t, manager.hooks[0](context.Background(), disabled, old))
	require.Empty(t, p.workloadPSIStates)
	require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
	require.False(t, p.evictionTriggered)
	require.False(t, p.reclaimedEvictionTriggered)
	require.True(t, p.detectionTime.IsZero())
	require.Equal(t, generation+2, p.detectionGeneration)
}

func TestSystemPressureDecoupledSelection(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPressureDecoupledSelection(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPressureDecoupledSelection(t *testing.T) {
	for _, tt := range []struct {
		name            string
		full, reclaimed bool
	}{
		{name: "none"},
		{name: "reclaimed", reclaimed: true},
		{name: "full", full: true},
		{name: "both", full: true, reclaimed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, _, _ := newSystemDecisionTest(t)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.MemoryPressureEvictionConfiguration.GracePeriod = 60
			conf.ReclaimedGracePeriod = 10
			conf.SystemEvictionRankingMetrics = nil
			p.detectionConfig = conf
			p.detectionTime = time.Now()
			p.evictionTriggered = tt.full
			p.reclaimedEvictionTriggered = tt.reclaimed
			shared := psiPod("shared")
			reclaimed := psiPod("reclaimed")
			reclaimed.Annotations[apiconsts.PodAnnotationQoSLevelKey] = apiconsts.PodAnnotationQoSLevelReclaimedCores
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			wantMet := pluginapi.ThresholdMetType_NOT_MET
			if tt.full || tt.reclaimed {
				wantMet = pluginapi.ThresholdMetType_HARD_MET
			}
			require.Equal(t, wantMet, resp.MetType)
			req := &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{shared, reclaimed}, TopN: 1}
			top, err := p.GetTopEvictionPods(context.Background(), req)
			require.NoError(t, err)
			if !tt.full && !tt.reclaimed {
				require.Empty(t, top.TargetPods)
				return
			}
			require.Len(t, top.TargetPods, 1, "both triggers share one TopN budget")
			if tt.full {
				require.Equal(t, shared.UID, top.TargetPods[0].UID)
				require.EqualValues(t, 60, top.DeletionOptions.GracePeriodSeconds)
			} else {
				require.Equal(t, reclaimed.UID, top.TargetPods[0].UID)
				require.EqualValues(t, 10, top.DeletionOptions.GracePeriodSeconds)
			}
			top, err = p.GetTopEvictionPods(context.Background(), req)
			require.NoError(t, err)
			require.Empty(t, top.TargetPods, "both triggers share one cooldown")
		})
	}
}
