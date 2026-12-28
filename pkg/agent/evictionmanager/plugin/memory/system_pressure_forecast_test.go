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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	kubeletmetric "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/kubelet"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func forecastTestConfig() staticconfig.SystemPressureTrendConfiguration {
	return staticconfig.SystemPressureTrendConfiguration{
		KubeletHorizon: 30 * time.Second, WatermarkHorizon: 45 * time.Second,
		MaxAge: 15 * time.Second, MaxGap: 15 * time.Second, Window: 30 * time.Second,
		MinRateBytesPerSecond: 256 << 20, MaxBytes: 32 << 30, MaxCapacityFraction: .025,
	}
}

type countingKubeletSummaryReader struct {
	metrictypes.MetricsFetcher
	reads int
}

func (r *countingKubeletSummaryReader) GetByStringIndex(key string) interface{} {
	if key == kubeletmetric.MemoryPressureSnapshotKey {
		r.reads++
	}
	return r.MetricsFetcher.GetByStringIndex(key)
}

func TestKubeletForecastPublicationAndRevocation(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name             string
		withKubeletStart bool
	}{{"with kubelet stats", true}, {"without optional kubelet stats", false}} {
		scenario := scenario
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			p, fetcher := kubeletTestPlugin()
			p.trendConfig = forecastTestConfig()
			reader := &countingKubeletSummaryReader{MetricsFetcher: fetcher}
			p.metaServer.MetricsFetcher = reader
			conf := dynamic.NewConfiguration()
			conf.EnableSystemLevelEviction = true
			conf.EnableSystemKubeletMemoryTrend = true
			conf.SystemKubeletMemoryHardThresholdOverride = exprPtr("6Gi")
			conf.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory")
			conf.SystemReclaimedEvictionPolicy = exprPtr("kubelet-allocatable-memory")
			p.dynamicConfig.SetDynamicConfiguration(conf)
			p.refreshDetectionConfig(conf)
			now := time.Now()
			start := now.Add(-time.Hour)
			for i, available := range []int64{26, 21, 16} {
				snap := &kubeletmetric.MemoryPressureSnapshot{
					NodeStartTime: start, PodCgroupStartTime: start,
					SampleTime: now.Add(time.Duration(i-2) * 6 * time.Second), CapacityBytes: 1400 * testGiB, AvailableBytes: available * testGiB,
				}
				if scenario.withKubeletStart {
					snap.KubeletStartTime = start
				}
				fetcher.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, snap)
				p.detectSystemPressures(ctx)
				reader.reads = 0
				raw, err := p.ThresholdMet(ctx, nil)
				require.Equal(t, 1, reader.reads, "raw and compensated pressure validate the same Summary")
				require.NoError(t, err)
				if i == 2 {
					require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, raw.MetType)
					require.Equal(t, EvictionScopeSystemMemory, raw.EvictionScope)
				} else {
					require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, raw.MetType)
				}
				require.Nil(t, raw.Condition)
				require.False(t, p.reclaimedEvictionTriggered)
			}
			// A fresher sample revokes the old forecast even though both samples are
			// above the original Katalyst threshold. Verification never re-predicts.
			current := *p.kubeletDecision
			updated := &kubeletmetric.MemoryPressureSnapshot{NodeStartTime: current.NodeStartTime, KubeletStartTime: current.KubeletStartTime, PodCgroupStartTime: current.PodCgroupStartTime, SampleTime: current.SampleTime, CapacityBytes: current.Capacity}
			updated.SampleTime = updated.SampleTime.Add(time.Nanosecond)
			updated.AvailableBytes = 24 * testGiB
			fetcher.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, updated)
			recovered, err := p.ThresholdMet(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, recovered.MetType)
			crossing := *updated
			crossing.SampleTime = crossing.SampleTime.Add(time.Nanosecond)
			crossing.AvailableBytes = 5 * testGiB
			fetcher.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &crossing)
			p.detectSystemPressures(ctx)
			raw, err := p.ThresholdMet(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, raw.MetType)
			require.NotNil(t, raw.Condition)
			require.True(t, p.reclaimedEvictionTriggered)

			off := syntax.DeepCopy(conf).(*dynamic.Configuration)
			off.EnableSystemKubeletMemoryTrend = false
			p.dynamicConfig.SetDynamicConfiguration(off)
			// The config change is consumed before another detector round.
			raw, err = p.ThresholdMet(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, raw.MetType)
			require.Zero(t, p.kubeletTrend.count)
		})
	}
}

func TestKubeletTrendDoesNotBypassUnavailableBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, fetcher := kubeletTestPlugin()
	p.trendConfig = forecastTestConfig()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.EnableSystemKubeletMemoryTrend = true
	reserve := resource.MustParse("80Gi")
	conf.SystemKubeletMemoryReserveOverride = &reserve
	p.refreshDetectionConfig(conf)
	reads := 0
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(context.Context) (*native.KubeletConfiguration, error) {
		reads++
		return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5Gi"}}, nil
	})
	now := time.Now()
	start := now.Add(-time.Hour)
	for i, available := range []int64{26, 21, 16} {
		fetcher.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &kubeletmetric.MemoryPressureSnapshot{
			NodeStartTime: start, KubeletStartTime: start, PodCgroupStartTime: start,
			SampleTime: now.Add(time.Duration(i-2) * 6 * time.Second), CapacityBytes: 1400 * testGiB, AvailableBytes: available * testGiB,
		})
		p.detectSystemPressures(ctx)
	}
	require.Equal(t, 3, reads, "trend adds no configuration reads")
	require.Nil(t, p.kubeletDecision, "the raw custom reserve needs node-domain capacity")
	require.Zero(t, p.kubeletTrend.count)
	for i := 0; i < 2; i++ {
		resp, err := p.ThresholdMet(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
		require.Empty(t, resp.EvictionScope)
		require.Nil(t, resp.Condition)
	}
}

func TestWatermarkTrendUsesExistingFullSelectionAndCooldown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	conf := makeConf()
	conf.SystemPressureUseWholePodRanking = true
	conf.SystemPressureTrend = forecastTestConfig()
	c := conf.GetDynamicConfiguration()
	c.EnableSystemLevelEviction = true
	c.EnableSystemWatermarkTrend = true
	c.SystemEvictionPolicy = exprPtr("system-watermark")
	c.SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
	c.SystemFreeMemoryThresholdMinimum = 20 * testGiB
	c.SystemWatermarkFullReclaimableFactor = 0
	c.SystemWatermarkReclaimedReclaimableFactor = 0
	c.SystemEvictionRankingMetrics = nil
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	now := time.Now()
	for i, available := range []uint64{34, 29, 24} {
		sample := systemWatermarkSample{startedAt: now.Add(time.Duration(i-2) * 6 * time.Second), freeBytes: available * testGiB, totalBytes: 1400 * testGiB}
		p.readSystemWatermark = func() (systemWatermarkSample, error) { return sample, nil }
		p.detectSystemPressures(ctx)
	}
	met, err := p.ThresholdMet(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, met.MetType)
	require.Equal(t, EvictionScopeSystemMemory, met.EvictionScope)
	require.Nil(t, met.Condition)
	require.False(t, p.reclaimedEvictionTriggered)
	victim := nativeQoSTestPod("victim", apiconsts.PodAnnotationQoSLevelSharedCores, v1.PodQOSBurstable, 120)
	request := &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{victim}, TopN: 1, EvictionScope: met.EvictionScope}
	selection, err := p.GetTopEvictionPods(ctx, request)
	require.NoError(t, err)
	require.Equal(t, []*v1.Pod{victim}, selection.TargetPods)
	selection, err = p.GetTopEvictionPods(ctx, request)
	require.NoError(t, err)
	require.Empty(t, selection.TargetPods, "compensated Full uses the existing cooldown")

	off := syntax.DeepCopy(c).(*dynamic.Configuration)
	off.EnableSystemWatermarkTrend = false
	p.dynamicConfig.SetDynamicConfiguration(off)
	met, err = p.ThresholdMet(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, met.MetType, "turning off compensation reveals the original waterline")
}

func TestTrendSwitchDoesNotDropInFlightRawWatermark(t *testing.T) {
	t.Parallel()
	for _, refreshDuringSample := range []bool{false, true} {
		p := watermarkTestPlugin()
		p.detectors = systemPressureDetectors()
		p.trendConfig = forecastTestConfig()
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.EnableSystemLevelEviction = true
		conf.EnableSystemWatermarkTrend = true
		conf.SystemEvictionPolicy = exprPtr("system-watermark")
		conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
		conf.SystemFreeMemoryThresholdMinimum = 40 * testGiB
		conf.SystemWatermarkFullReclaimableFactor = 0
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.EnableSystemWatermarkTrend = false
		p.readSystemWatermark = func() (systemWatermarkSample, error) {
			p.dynamicConfig.SetDynamicConfiguration(next)
			if refreshDuringSample {
				_, err := p.ThresholdMet(context.Background(), nil)
				require.NoError(t, err)
			}
			return systemWatermarkSample{startedAt: time.Now(), freeBytes: 20 * testGiB, totalBytes: 1500 * testGiB}, nil
		}
		p.detectSystemPressures(context.Background())
		resp, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType, "refresh during sample: %t", refreshDuringSample)
		require.Equal(t, EvictionScopeSystemMemory, resp.EvictionScope)
		require.Zero(t, p.watermarkTrend.count, "old trend work must not survive disabling the switch")
	}
}

func TestHostMemoryPSIIsAnIndependentFullSignal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, _ := kubeletTestPlugin()
	p.hostPSIConfig = hostPSITestConfig()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.SystemEvictionPolicy = exprPtr("host-memory-psi")
	p.readSystemWatermark = func() (systemWatermarkSample, error) {
		t.Fatal("host PSI must not read system-watermark")
		return systemWatermarkSample{}, nil
	}
	end := time.Now()
	for i := 0; i < 3; i++ {
		sample := hostMemoryStallSample{
			at:           end.Add(time.Duration(i-2) * 5 * time.Second),
			fullTotalUS:  uint64(i * 100000),
			freeBytes:    19 * testGiB,
			availBytes:   32 * testGiB,
			totalBytes:   1500 * testGiB,
			pgscanDirect: uint64(i * 50),
		}
		p.readHostMemoryStall = func() hostMemoryStallSample { return sample }
		p.detectSystemPressures(ctx)
		resp, err := p.ThresholdMet(ctx, nil)
		require.NoError(t, err)
		if i < 2 {
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
		} else {
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
			require.Equal(t, EvictionScopeSystemMemory, resp.EvictionScope)
		}
		require.Nil(t, resp.Condition)
		require.False(t, p.reclaimedEvictionTriggered)
	}
	emitter := &systemSampleMetrics{samples: make(map[string]int64)}
	p.emitter = emitter
	p.readHostMemoryStall = func() hostMemoryStallSample { return hostMemoryStallSample{} }
	p.detectSystemPressures(ctx)
	require.Equal(t, int64(1), emitter.samples["host-memory-psi/"+metricsTagValueSignalError])
	resp, err := p.ThresholdMet(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)

	next := syntax.DeepCopy(conf).(*dynamic.Configuration)
	next.SystemEvictionPolicy = exprPtr("disabled")
	p.dynamicConfig.SetDynamicConfiguration(next)
	p.readHostMemoryStall = func() hostMemoryStallSample {
		t.Fatal("host PSI must not be sampled without explicit opt-in")
		return hostMemoryStallSample{}
	}
	p.detectSystemPressures(ctx)
	require.Zero(t, p.hostMemoryPSI.count)

	// A later AQC opt-in can select PSI on an agent started with a slow sampler.
	p.syncPeriod = 20 * time.Second
	p.dynamicConfig.SetDynamicConfiguration(conf)
	p.detectSystemPressures(ctx)
	require.Equal(t, int64(2), emitter.samples["host-memory-psi/"+metricsTagValueSignalError])
	resp, err = p.ThresholdMet(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}
