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
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/kcc"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func TestInvalidSystemPolicyReadinessIsolation(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testInvalidSystemPolicyReadinessIsolation(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testInvalidSystemPolicyReadinessIsolation(t *testing.T) {
	general.UnregisterHealthCheck(EvictionPluginNameSystemMemoryPressure)
	general.RegisterHeartbeatCheck(EvictionPluginNameSystemMemoryPressure, time.Minute, general.HealthzCheckStateNotReady, 0)
	t.Cleanup(func() { general.UnregisterHealthCheck(EvictionPluginNameSystemMemoryPressure) })
	for _, expr := range []string{"workload-mem-psi &&", "()", " ", "workload-mem-psi system-kswapd-steal"} {
		t.Run(expr, func(t *testing.T) {
			p, _, _ := newPSITest(t)
			conf := dynamic.NewConfiguration()
			conf.EnableSystemLevelEviction = true
			conf.SystemEvictionPolicy = &expr
			conf.SystemFreeMemoryThresholdMinimum = 10
			p.dynamicConfig.SetDynamicConfiguration(conf)
			fetcher := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{}).(*metric.FakeMetricsFetcher)
			p.metaServer.MetricsFetcher = fetcher
			setWatermarkTestSample(p, 100, 100, 0)
			p.detectSystemPressures(context.Background())
			require.Error(t, p.evictionPolicy.err)
			require.Equal(t, actionNoop, p.evictionAction())
			require.Empty(t, p.workloadPSIStates)
			require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
			// Repeated refreshes reuse the diagnostic instead of parsing/logging
			// the same invalid publication every sampling cycle.
			parseErr := p.evictionPolicy.err
			p.refreshDetectionConfig(conf)
			require.Same(t, parseErr, p.evictionPolicy.err)
			setWatermarkTestSample(p, 0, 100, 0)
			p.detectSystemPressures(context.Background())
			require.Equal(t, actionReclaimedEviction, p.evictionAction())
			require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
			p.metaServer.MetricsFetcher = metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
			p.readSystemWatermark = func() (systemWatermarkSample, error) { return systemWatermarkSample{}, os.ErrNotExist }
			p.detectSystemPressures(context.Background())
			require.False(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameSystemMemoryPressure)].Ready)
		})
	}
}

func TestInvalidSystemPolicyHotCorrection(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testInvalidSystemPolicyHotCorrection(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testInvalidSystemPolicyHotCorrection(t *testing.T) {
	mockey.PatchConvey("invalid policy blocks full eviction while PSI reclaim stays active", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		p, f, root, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		for i := 0; i < 3; i++ {
			pod := psiPod(string(rune('a' + i)))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: filepath.Join(root, pod.Name), MappingRevision: 1})
		}
		setWatermarkTestSample(p, 100, 100, 0)
		conf := dynamic.NewConfiguration()
		conf.EnableSystemLevelEviction = true
		conf.SystemFreeMemoryThresholdMinimum = 0
		p.dynamicConfig.SetDynamicConfiguration(conf)
		// Prime root & leaf baselines.
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionEviction, p.evictionAction())
		require.NotEmpty(t, p.workloadPSIStates)
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("workload-mem-psi &&")
		p.dynamicConfig.SetDynamicConfiguration(next)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionReclaimedEviction, p.evictionAction())
		require.NotEmpty(t, p.workloadPSIStates)
		corrected := syntax.DeepCopy(next).(*dynamic.Configuration)
		corrected.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionTriggerWorkloadMemPSI)
		p.memPressureDuration = 15
		p.dynamicConfig.SetDynamicConfiguration(corrected)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.NoError(t, p.evictionPolicy.err)
		require.Equal(t, actionNoop, p.evictionAction(), "changed PSI duration restarts continuous sampling")
		require.NotEmpty(t, p.workloadPSIStates)
		p.memPressureDuration = 0
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionEviction, p.evictionAction())
	})
}

type systemPolicyHookManager struct {
	kcc.DummyConfigurationManager
	hooks []kcc.ConfigurationHook
}

func (m *systemPolicyHookManager) AddConfigHook(hooks ...kcc.ConfigurationHook) {
	m.hooks = append(m.hooks, hooks...)
}

func TestWorkloadPSIEmptySample(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIEmptySample(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIEmptySample(t *testing.T) {
	mockey.PatchConvey("an unreadable cgroup v2 PSI root is an error", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, _, root, h := newPSITestWithHarness(t)
		h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
			return cgroupMemorySnapshot{}, errors.New("root read failed")
		}
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.Error(t, err)
		require.Equal(t, systemPressureResult{}, action)
		require.NotContains(t, p.workloadPSIStates, root)
	})
}

func TestSystemPolicyHookResetsRapidChanges(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	meta := makeMetaServer()
	manager := &systemPolicyHookManager{}
	meta.ConfigurationManager = manager
	p := NewSystemPressureEvictionPlugin(nil, nil, meta, nil, conf).(*SystemPressureEvictionPlugin)
	require.Len(t, manager.hooks, 1)
	old := conf.GetDynamicConfiguration()
	p.detectionConfig = old
	p.workloadPSIStates = map[string]workloadPSIState{"root": {since: time.Now()}}
	p.detectionTime = time.Now()
	p.evictionTriggered = true
	next := syntax.DeepCopy(old).(*dynamic.Configuration)
	next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionPolicyDisabled)
	require.NoError(t, manager.hooks[0](context.Background(), old, next))
	require.NoError(t, manager.hooks[0](context.Background(), next, old))
	// A -> B -> A invalidates old decisions but preserves independent PSI.
	require.NotEmpty(t, p.workloadPSIStates)
	require.True(t, p.detectionTime.IsZero())
	require.Equal(t, actionNoop, p.evictionAction())
}

func exprPtr(expr string) *string { return &expr }

func TestSystemKswapdPressureReliableSamples(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"zero-time", "epoch", "future", "stale", "rollback", "reset", "gap", "error", "low", "repeated", "same-time-changed"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			p, err := makeSystemPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			p.syncPeriod = 10 * time.Second
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemKswapdRateThreshold = 10
			conf.SystemKswapdRateExceedDurationThreshold = 20
			start := time.Now().Add(-25 * time.Second)
			for i := 0; i < 3; i++ {
				at := start.Add(time.Duration(i) * 10 * time.Second)
				setKswapdTestSample(p, uint64(i)*1000, at)
				result, err := p.detectSystemKswapdStealPressure(conf)
				require.NoError(t, err)
				require.Equal(t, systemPressureResult{fullEviction: i == 2, reclaimedEviction: i == 2}, result)
			}
			at, counter := time.Now(), uint64(3000)
			switch kind {
			case "zero-time":
				at = time.Time{}
			case "epoch":
				at = time.Unix(0, 0)
			case "future":
				at = time.Now().Add(time.Minute)
			case "stale":
				at = time.Now().Add(-31 * time.Second)
			case "rollback":
				at = start.Add(time.Second)
			case "reset":
				counter = 1
			case "gap":
				p.kswapdStealPreviousCycleTime = at.Add(-31 * time.Second)
			case "low":
				counter = 2001
			case "repeated":
				at, counter = start.Add(20*time.Second), 2000
			case "same-time-changed":
				at, counter = start.Add(20*time.Second), 1
			}
			setKswapdTestSample(p, counter, at)
			if kind == "error" {
				p.readKswapdSteal = func() (uint64, time.Time, error) { return 0, time.Time{}, os.ErrNotExist }
			}
			result, err := p.detectSystemKswapdStealPressure(conf)
			if kind == "error" || kind == "zero-time" || kind == "epoch" || kind == "future" || kind == "stale" || kind == "same-time-changed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, systemPressureResult{}, result)
			if kind != "repeated" {
				require.Nil(t, p.kswapdStealRateExceedStartTime)
			}
		})
	}
}

func TestSystemPolicyCycleAndHotUpdate(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPolicyCycleAndHotUpdate(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPolicyCycleAndHotUpdate(t *testing.T) {
	mockey.PatchConvey("detectors feed policy independently", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, root, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		for i := 0; i < 3; i++ {
			pod := psiPod(string(rune('a' + i)))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: filepath.Join(root, pod.Name), MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, path string) string { return path }).Build()
		setWatermarkTestSample(p, 100, 100, 0)
		current := p.dynamicConfig.GetDynamicConfiguration()
		current.SystemFreeMemoryThresholdMinimum = 0
		// Prime root and leaf baselines.
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionEviction, p.evictionAction())
		resp, e := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, e)
		require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
		// Neither a default policy nor a disabled kswapd source reads the kswapd counter.
		require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
		next := syntax.DeepCopy(current).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionTriggerWorkloadMemPSI + " && " + evictionconfig.SystemEvictionTriggerSystemKswapdSteal)
		p.dynamicConfig.SetDynamicConfiguration(next)
		resp, e = p.ThresholdMet(context.Background(), nil)
		require.NoError(t, e)
		require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
		require.NotEmpty(t, p.workloadPSIStates)
		p.readKswapdSteal = func() (uint64, time.Time, error) { return 0, time.Time{}, os.ErrNotExist }
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionReclaimedEviction, p.evictionAction(), "unavailable AND source blocks escalation but PSI reclaimed stage survives")
		require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
		// Source failure must not erase a valid watermark decision.
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		next.SystemFreeMemoryThresholdMinimum = 200
		p.dynamicConfig.SetDynamicConfiguration(next)
		f.sourceErr = os.ErrNotExist
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionReclaimedEviction, p.evictionAction())
		// With both sources enabled, a PSI inventory failure must block AND
		// but not a separate kswapd OR group.
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		psi, kswapd := evictionconfig.SystemEvictionTriggerWorkloadMemPSI, evictionconfig.SystemEvictionTriggerSystemKswapdSteal
		next.SystemFreeMemoryThresholdMinimum = 0
		next.SystemKswapdRateThreshold = 10
		next.SystemKswapdRateExceedDurationThreshold = 0
		next.SystemEvictionPolicy = exprPtr(psi + " && " + kswapd)
		p.dynamicConfig.SetDynamicConfiguration(next)
		start := time.Now().Add(-time.Second)
		setKswapdTestSample(p, 0, start)
		h.advance()
		p.detectSystemPressures(context.Background())
		second := time.Now()
		setKswapdTestSample(p, 1000, second)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionNoop, p.evictionAction())
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("(" + psi + " && " + kswapd + ") || " + kswapd)
		p.dynamicConfig.SetDynamicConfiguration(next)
		h.advance()
		p.detectSystemPressures(context.Background())
		third := time.Now()
		setKswapdTestSample(p, 2000, third)
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionEviction, p.evictionAction())
		// A disabled policy stops full eviction, not independent PSI reclaim.
		next = syntax.DeepCopy(next).(*dynamic.Configuration)
		next.SystemFreeMemoryThresholdMinimum = 0
		next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionPolicyDisabled)
		p.dynamicConfig.SetDynamicConfiguration(next)
		f.sourceErr = nil
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionReclaimedEviction, p.evictionAction())
		require.NotEmpty(t, p.workloadPSIStates)
	})
}

func TestSystemPolicyPublicationDuringSampling(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPolicyPublicationDuringSampling(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPolicyPublicationDuringSampling(t *testing.T) {
	mockey.PatchConvey("old policy cannot publish a decision", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, _, _, h := newPSITestWithHarness(t)
		h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
			next := makeConf().GetDynamicConfiguration()
			next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionPolicyDisabled)
			p.dynamicConfig.SetDynamicConfiguration(next)
			return cgroupMemorySnapshot{}, nil
		}
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionNoop, p.evictionAction())
		require.True(t, p.detectionTime.IsZero())
	})
}

func TestSystemPolicyPublicationDuringSelection(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPolicyPublicationDuringSelection(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPolicyPublicationDuringSelection(t *testing.T) {
	mockey.PatchConvey("selected victims cannot use an old policy", t, func() {
		p, e := makeSystemPressureEvictionPlugin(makeConf())
		require.NoError(t, e)
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionRankingMetrics = []string{"native.qos.pod"}
		p.refreshDetectionConfig(conf)
		p.detectionTime = time.Now()
		p.evictionTriggered = true
		calls := 0
		mockey.Mock((*EvictionHelper).selectTopNPodsToEvictByMetrics).To(func(_ *EvictionHelper, pods []*v1.Pod, _ uint64, _ int, _ int, _ []string, selected map[string]*v1.Pod) {
			calls++
			selected[string(pods[0].UID)] = pods[0]
			next := syntax.DeepCopy(conf).(*dynamic.Configuration)
			next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionPolicyDisabled)
			p.dynamicConfig.SetDynamicConfiguration(next)
		}).Build()
		resp, e := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("p")}, TopN: 1})
		require.NoError(t, e)
		require.Equal(t, 1, calls)
		require.Empty(t, resp.TargetPods)
		require.True(t, p.lastEvictionTime.IsZero(), "a discarded selection must not consume cooldown")
	})
}

func TestSystemPolicyUnavailableSourceAndKswapdCycle(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testSystemPolicyUnavailableSourceAndKswapdCycle(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testSystemPolicyUnavailableSourceAndKswapdCycle(t *testing.T) {
	mockey.PatchConvey("unsupported PSI does not weaken AND and kswapd executes when enabled", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		p, _, _, h := newPSITestWithHarness(t)
		psi, kswapd := evictionconfig.SystemEvictionTriggerWorkloadMemPSI, evictionconfig.SystemEvictionTriggerSystemKswapdSteal
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr(psi + " && " + kswapd)
		conf.SystemKswapdRateThreshold = 10
		conf.SystemKswapdRateExceedDurationThreshold = 0
		conf.SystemFreeMemoryThresholdMinimum = 0
		h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
			t.Fatal("unsupported PSI must not execute")
			return cgroupMemorySnapshot{}, nil
		}
		start := time.Now().Add(-10 * time.Second)
		setWatermarkTestSample(p, 100, 100, 0)
		setKswapdTestSample(p, 0, start)
		p.detectSystemPressures(context.Background())
		second := time.Now()
		setKswapdTestSample(p, 1000, second)
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionNoop, p.evictionAction())
		require.NotNil(t, p.kswapdStealRateExceedStartTime, "enabled kswapd really executed")
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemEvictionPolicy = exprPtr("(" + psi + " && " + kswapd + ") || " + kswapd)
		p.dynamicConfig.SetDynamicConfiguration(next)
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionNoop, p.evictionAction(), "a repeated sample cannot authorize a new decision")
		require.NotNil(t, p.kswapdStealRateExceedStartTime, "unchanged kswapd sampling preserves its continuous duration")
		third := time.Now()
		setKswapdTestSample(p, 2000, third)
		p.detectSystemPressures(context.Background())
		require.Equal(t, actionEviction, p.evictionAction(), "independent OR group still triggers")
	})
}

func TestSystemPolicyParallelReaders(t *testing.T) {
	t.Parallel()
	p, e := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, e)
	p.refreshDetectionConfig(p.dynamicConfig.GetDynamicConfiguration())
	p.detectionTime = time.Now()
	p.evictionTriggered = true
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				_, _ = p.ThresholdMet(context.Background(), nil)
				_, _ = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("p")}, TopN: 1})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 20; n++ {
			next := syntax.DeepCopy(p.dynamicConfig.GetDynamicConfiguration()).(*dynamic.Configuration)
			next.SystemEvictionPolicy = exprPtr(evictionconfig.SystemEvictionPolicyDisabled)
			p.dynamicConfig.SetDynamicConfiguration(next)
			p.detectSystemPressures(context.Background())
		}
	}()
	wg.Wait()
	p.detectionTime = time.Now().Add(-4 * p.syncPeriod)
	resp, e := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, e)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}
