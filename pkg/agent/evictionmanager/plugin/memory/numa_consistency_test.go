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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

func setNumaTestSnapshot(p *NumaMemoryPressurePlugin, samples map[int]numaZoneSample) {
	p.sampler.snapshotMutex.Lock()
	defer p.sampler.snapshotMutex.Unlock()
	p.sampler.latestSnapshot = &numaZoneSnapshot{startedAt: time.Now(), ok: len(samples) > 0, samples: samples}
}

// Only selection-unit tests seed plans directly. Round tests below produce
// decisions through ThresholdMet, as the eviction manager does.
func seedNumaTestPlan(p *NumaMemoryPressurePlugin) {
	p.state.plan.config = p.dynamicConfig.GetDynamicConfiguration().MemoryPressureEvictionConfiguration
	p.state.generation++
}

func TestNumaSamplingSerialOwnerAndTiming(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	var active, maximum, calls int32
	p.sampler.reader = func() []machine.NormalZoneInfo {
		a := atomic.AddInt32(&active, 1)
		if a > atomic.LoadInt32(&maximum) {
			atomic.StoreInt32(&maximum, a)
		}
		defer atomic.AddInt32(&active, -1)
		atomic.AddInt32(&calls, 1)
		time.Sleep(10 * time.Millisecond)
		return []machine.NormalZoneInfo{{Free: 90, FreeValid: true, Min: 10, MinValid: true, Low: 100, LowValid: true}}
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); p.sampler.read(context.Background()) }()
	}
	wg.Wait()
	require.EqualValues(t, 1, atomic.LoadInt32(&maximum))
	require.EqualValues(t, 4, atomic.LoadInt32(&calls))
	require.GreaterOrEqual(t, time.Since(p.sampler.latest().startedAt), 10*time.Millisecond)
	require.Zero(t, p.sampler.latest().samples[0].SlabReclaimable)
	p.sampler.clear()
	p.sampler.read(context.Background())
	require.NotNil(t, p.sampler.latest())
	require.EqualValues(t, 5, atomic.LoadInt32(&calls))
}

func TestNumaCachedSamplesAdvancePerDetection(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaSafeAvailableEvictionGateEnabled = true
	cfg.NumaSafeAvailableConsecutiveTimes = 3
	cfg.NumaFreeBelowWatermarkTimesThreshold = 12
	cfg.NumaSafeAvailableNormalSamplePeriod = time.Minute
	cfg.NumaSafeAvailableFastSamplePeriod = time.Minute
	p.metaServer.SetPodFetcher(&pod.PodFetcherStub{})
	p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
	reads := 0
	p.sampler.reader = func() []machine.NormalZoneInfo { reads++; return nil }
	p.state.pressureCounts[0] = 3
	setNumaTestSnapshot(p, map[int]numaZoneSample{0: {Free: 90, Min: 10, MinValid: true, Low: 100, LowValid: true}})
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, 5, p.state.pressureCounts[0])
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, 7, p.state.pressureCounts[0], "counts follow driver rounds, not sample identity")
	require.Zero(t, reads, "a fresh sample is reusable")
	p.sampler.clear()
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
	require.Zero(t, p.state.pressureCounts[0])
	require.Empty(t, p.state.plan.decisions)
	require.Equal(t, 1, reads)
}

func TestNumaRoundPlanSurvivesLaterBackgroundSamples(t *testing.T) {
	t.Parallel()
	for _, failure := range []bool{false, true} {
		failure := failure
		name := "recovery"
		if failure {
			name = "read failure"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			numaHealthzTestMu.Lock()
			defer numaHealthzTestMu.Unlock()
			p, err := makeNumaPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			cfg := p.dynamicConfig.GetDynamicConfiguration()
			cfg.NumaSafeAvailableEvictionGateEnabled = true
			cfg.NumaSafeAvailableConsecutiveTimes = 3
			cfg.NumaFreeBelowWatermarkTimesThreshold = 12
			cfg.NumaSafeAvailableNormalSamplePeriod = 20 * time.Millisecond
			cfg.NumaSafeAvailableFastSamplePeriod = 20 * time.Millisecond
			cfg.NumaSafeReclaimableFactor = 0
			p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
			p.metaServer.SetPodFetcher(&pod.PodFetcherStub{})
			var changed int32
			p.sampler.reader = func() []machine.NormalZoneInfo {
				if atomic.LoadInt32(&changed) != 0 && failure {
					return nil
				}
				free := uint64(40)
				if atomic.LoadInt32(&changed) != 0 {
					free = 200
				}
				return []machine.NormalZoneInfo{{Node: 0, Free: free, FreeValid: true, Min: 10, MinValid: true, Low: 100, LowValid: true}}
			}
			p.Start()
			defer p.Stop()
			p.Lock()
			p.state.pressureCounts[0] = 12
			p.Unlock()
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
			p.Lock()
			generation, count := p.state.generation, p.state.pressureCounts[0]
			p.Unlock()
			fetcher := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			setSafeZoneGateNumaTotal(t, fetcher, 0, safeZoneGateTestNumaTotal)
			candidate := makeSafeZoneGateReclaimedPod("round-uid", "round-pod", map[int]float64{0: 1 << 30}, fetcher)
			atomic.StoreInt32(&changed, 1)
			require.Eventually(t, func() bool {
				s := p.sampler.latest()
				return s != nil && ((!s.ok && failure) || (!failure && s.samples[0].Free == 200))
			}, time.Second, time.Millisecond)
			top, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}})
			require.NoError(t, err)
			require.Len(t, top.TargetPods, 1, "GetTop consumes the finalized detection, not a newer sample")
			p.Lock()
			gotGeneration, gotCount := p.state.generation, p.state.pressureCounts[0]
			p.Unlock()
			require.Equal(t, generation, gotGeneration)
			require.Equal(t, count, gotCount, "background samples never advance or erase counts")
			resp, err = p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType, "the next detection consumes recovery/failure")
			top, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}})
			require.NoError(t, err)
			require.Empty(t, top.TargetPods)
		})
	}
}

func TestNumaRoundConfigurationSnapshot(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaSafeAvailableEvictionGateEnabled = true
	cfg.NumaSafeAvailableConsecutiveTimes = 3
	cfg.NumaFreeBelowWatermarkTimesThreshold = 12
	cfg.ReclaimedGracePeriod = 11
	p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
	p.metaServer.SetPodFetcher(&pod.PodFetcherStub{})
	setNumaTestSnapshot(p, map[int]numaZoneSample{0: {Free: 90, Min: 10, MinValid: true, Low: 100, LowValid: true}})
	p.state.pressureCounts[0] = 3
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	fetcher := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	setSafeZoneGateNumaTotal(t, fetcher, 0, safeZoneGateTestNumaTotal)
	candidate := makeSafeZoneGateReclaimedPod("config-uid", "config-pod", map[int]float64{0: 1 << 30}, fetcher)
	request := &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}}
	// Match KCC publication: replace the configuration rather than mutating
	// the object already retained by the in-flight detection.
	next := makeConf().GetDynamicConfiguration()
	next.NumaSafeAvailableEvictionGateEnabled = true
	next.NumaSafeAvailableConsecutiveTimes = 2
	next.NumaFreeBelowWatermarkTimesThreshold = 12
	next.NumaSafeReclaimableFactor = 0.75
	next.NumaVictimMinimumUtilizationThreshold = 1
	next.ReclaimedGracePeriod = 22
	p.dynamicConfig.SetDynamicConfiguration(next)
	top, err := p.GetTopEvictionPods(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, top.TargetPods, 1)
	require.EqualValues(t, 11, top.DeletionOptions.GracePeriodSeconds)
	require.Equal(t, 5, p.state.pressureCounts[0], "GetTop must not rebase counts")
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Same(t, next.MemoryPressureEvictionConfiguration, p.state.plan.config)
	require.Equal(t, 1, p.state.pressureCounts[0], "new local thresholds rebase at detection")
}

func TestNumaValidZeroLowUsesEffectiveGuard(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	p.metaServer.SetPodFetcher(&pod.PodFetcherStub{})
	p.sampler.reader = func() []machine.NormalZoneInfo {
		return []machine.NormalZoneInfo{{Free: 10, FreeValid: true, MinValid: true, LowValid: true, FileInactive: 64}}
	}
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaSafeAvailableEvictionGateEnabled = true
	cfg.NumaSafeAvailableConsecutiveTimes = 3
	cfg.NumaFreeBelowWatermarkTimesThreshold = 12
	cfg.NumaSafeReclaimableFactor = 0
	p.memGuardPages, p.memGapPages, p.memLowReservePages = 20, 0, 0
	p.state.pressureCounts[0] = 3
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
	require.Equal(t, 20, p.state.plan.decisions[0].watermark.low)
}

func TestNumaSlowSampleRejectedAtDetection(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaSafeAvailableEvictionGateEnabled = true
	cfg.NumaSafeAvailableNormalSamplePeriod = time.Millisecond
	cfg.NumaSafeAvailableFastSamplePeriod = time.Millisecond
	p.sampler.reader = func() []machine.NormalZoneInfo {
		time.Sleep(10 * time.Millisecond)
		return []machine.NormalZoneInfo{{Free: 0, FreeValid: true, Min: 10, MinValid: true, Low: 100, LowValid: true}}
	}
	p.state.pressureCounts[0] = 12
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
	require.Empty(t, p.state.pressureCounts)
	require.Empty(t, p.state.plan.decisions)
}

func TestNumaSampleMissingLowClearsNormalPressure(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	p.dynamicConfig.GetDynamicConfiguration().NumaSafeAvailableEvictionGateEnabled = true
	p.state.pressureCounts[0] = 12
	setNumaTestSnapshot(p, map[int]numaZoneSample{0: {Free: 100, Min: 10, MinValid: true}})
	p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Zero(t, p.state.pressureCounts[0])
	require.Equal(t, actionNoop, p.state.plan.decisions[0].action)
}

func TestNumaMetricsFallbackCountsAcrossRounds(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaFreeBelowWatermarkTimesReclaimedThreshold = 3
	cfg.NumaFreeBelowWatermarkTimesThreshold = 12
	p.sampler.reader = func() []machine.NormalZoneInfo { return nil }
	fetcher := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	now := time.Now()
	fetcher.SetNodeMetric(consts.MetricMemScaleFactorSystem, utilmetric.MetricData{Value: 600, Time: &now})
	for _, id := range p.metaServer.CPUDetails.NUMANodes().ToSliceNoSortInt() {
		fetcher.SetNumaMetric(id, consts.MetricMemTotalNuma, utilmetric.MetricData{Value: 50 << 30, Time: &now})
		fetcher.SetNumaMetric(id, consts.MetricMemFreeNuma, utilmetric.MetricData{Value: 1 << 30, Time: &now})
	}
	for i := 0; i < 3; i++ {
		_, err = p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
	}
	require.Greater(t, p.state.pressureCounts[0], 3)
	require.Equal(t, actionReclaimedEviction, p.state.plan.decisions[0].action)
}

func TestNumaEmergencyElevenPlateau(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration().MemoryPressureEvictionConfiguration
	cfg.NumaFreeBelowWatermarkTimesThreshold = 12
	cfg.NumaFreeConstraintFastEvictionWaitCycle = 1
	for i := 0; i < 8; i++ {
		require.NoError(t, p.detectNumaWatermarkPressure(0, 0, 10, 100, false, cfg))
		require.Equal(t, 11, p.state.pressureCounts[0])
		require.Equal(t, actionReclaimedEviction, p.state.plan.decisions[0].action)
	}
}

type blockingNumaSelectionMetricsFetcher struct {
	*metric.FakeMetricsFetcher
	entered, release chan struct{}
	once             sync.Once
}

func (f *blockingNumaSelectionMetricsFetcher) GetNumaMetric(id int, name string) (utilmetric.MetricData, error) {
	if id == 0 && name == consts.MetricMemTotalNuma {
		f.once.Do(func() { close(f.entered); <-f.release })
	}
	return f.FakeMetricsFetcher.GetNumaMetric(id, name)
}

// Record only finalized target counts. Candidate metrics may be emitted while
// selecting, but a discarded response must not be reported as a successful result.
type numaTargetCountEmitter struct {
	metrics.DummyMetrics
	mu     sync.Mutex
	values []int64
}

func (e *numaTargetCountEmitter) StoreInt64(key string, value int64, _ metrics.MetricTypeName, _ ...metrics.MetricTag) error {
	if key == metricsNameNumberOfTargetPods {
		e.mu.Lock()
		e.values = append(e.values, value)
		e.mu.Unlock()
	}
	return nil
}

func (e *numaTargetCountEmitter) counts() []int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]int64(nil), e.values...)
}

func TestNumaSelectionInFlightTransitions(t *testing.T) {
	t.Parallel()
	for _, transition := range []string{"new detection", "stop", "delegation", "cancel", "disable"} {
		transition := transition
		t.Run(transition, func(t *testing.T) {
			t.Parallel()
			p, err := makeNumaPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
			p.sampler.reader = func() []machine.NormalZoneInfo {
				return []machine.NormalZoneInfo{{Free: 40, FreeValid: true, Min: 10, MinValid: true, Low: 100, LowValid: true}}
			}
			fetcher := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			setSafeZoneGateNumaTotal(t, fetcher, 0, safeZoneGateTestNumaTotal)
			candidate := makeSafeZoneGateReclaimedPod("inflight-uid", "inflight-pod", map[int]float64{0: 1 << 30}, fetcher)
			seedNumaTestPlan(p)
			p.state.pressureCounts[0] = 12
			p.state.plan.decisions[0] = numaEvictionDecision{action: actionEviction, watermark: &numaWatermarkSnapshot{valid: true, free: 40, min: 10, low: 100}}
			blocking := &blockingNumaSelectionMetricsFetcher{FakeMetricsFetcher: fetcher, entered: make(chan struct{}), release: make(chan struct{})}
			p.metaServer.SetMetricFetcher(blocking)
			emitter := &numaTargetCountEmitter{}
			p.emitter = emitter
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			selected := make(chan struct{})
			var response *pluginapi.GetTopEvictionPodsResponse
			var selectionErr error
			var once sync.Once
			unblock := func() { once.Do(func() { close(blocking.release) }) }
			t.Cleanup(func() {
				unblock()
				select {
				case <-selected:
				case <-time.After(3 * time.Second):
					t.Error("selection did not exit")
				}
			})
			go func() {
				response, selectionErr = p.GetTopEvictionPods(ctx, &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}})
				close(selected)
			}()
			select {
			case <-blocking.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("selection did not reach metric read")
			}
			switch transition {
			case "new detection":
				resp, err := p.ThresholdMet(context.Background(), nil)
				require.NoError(t, err)
				require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
			case "stop":
				numaHealthzTestMu.Lock()
				p.Stop()
				numaHealthzTestMu.Unlock()
			case "delegation":
				p.SetDelegated(true)
			case "cancel":
				cancel()
			case "disable":
				next := makeConf().GetDynamicConfiguration()
				next.EnableNumaLevelEviction = false
				p.dynamicConfig.SetDynamicConfiguration(next)
			}
			p.Lock()
			version, plan := p.state.generation, p.state.plan
			p.Unlock()
			unblock()
			select {
			case <-selected:
			case <-time.After(3 * time.Second):
				t.Fatal("selection did not finish")
			}
			require.NoError(t, selectionErr)
			require.Empty(t, response.TargetPods)
			require.Empty(t, emitter.counts(), "discarded selection must not emit a successful target count")
			p.Lock()
			gotVersion, gotPlan := p.state.generation, p.state.plan
			p.Unlock()
			require.Equal(t, version, gotVersion)
			require.Equal(t, plan, gotPlan, "old selection does not mutate the current plan")
		})
	}
}

type numaSelectionMetricsFetcher struct {
	*metric.FakeMetricsFetcher
	calls map[int]int
}

func (f *numaSelectionMetricsFetcher) GetNumaMetric(id int, name string) (utilmetric.MetricData, error) {
	f.calls[id]++
	return f.FakeMetricsFetcher.GetNumaMetric(id, name)
}

func TestNumaSelectionDoesNotFetchIdleNumaMetrics(t *testing.T) {
	t.Parallel()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	fetcher := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	setSafeZoneGateNumaTotal(t, fetcher, 0, safeZoneGateTestNumaTotal)
	candidate := makeSafeZoneGateReclaimedPod("active-uid", "active-pod", map[int]float64{0: 1 << 30}, fetcher)
	counting := &numaSelectionMetricsFetcher{FakeMetricsFetcher: fetcher, calls: make(map[int]int)}
	p.metaServer.SetMetricFetcher(counting)
	emitter := &numaTargetCountEmitter{}
	p.emitter = emitter
	seedNumaTestPlan(p)
	p.state.plan.decisions = map[int]numaEvictionDecision{0: {action: actionEviction}, 1: {action: actionNoop}}
	top, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}})
	require.NoError(t, err)
	require.Len(t, top.TargetPods, 1)
	require.Positive(t, counting.calls[0])
	require.Zero(t, counting.calls[1])
	require.Equal(t, []int64{1}, emitter.counts(), "valid selection emits the returned target count once")

	// An accepted plan can have no qualifying candidates; it still reports a
	// successful zero-target result, unlike a discarded in-flight selection.
	p.state.plan.decisions = map[int]numaEvictionDecision{1: {action: actionEviction}}
	top, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{TopN: 1, ActivePods: []*v1.Pod{candidate}})
	require.NoError(t, err)
	require.Empty(t, top.TargetPods)
	require.Equal(t, []int64{1, 0}, emitter.counts())
}
