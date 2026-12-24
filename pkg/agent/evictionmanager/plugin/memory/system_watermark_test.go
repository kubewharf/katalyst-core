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

	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func watermarkTestBytes(v uint64) *uint64 { return &v }

func setWatermarkTestSample(p *SystemPressureEvictionPlugin, free, total uint64, scale int64) {
	p.readSystemWatermark = func() (systemWatermarkSample, error) {
		return systemWatermarkSample{startedAt: time.Now(), freeBytes: free, totalBytes: total, watermarkScaleFactor: scale}, nil
	}
}

func watermarkTestPlugin() *SystemPressureEvictionPlugin {
	conf := dynamic.NewDynamicAgentConfiguration()
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	conf.GetDynamicConfiguration().SystemFreeMemoryThresholdMinimum = 10
	conf.GetDynamicConfiguration().SystemEvictionPolicy = exprPtr("system-watermark")
	conf.GetDynamicConfiguration().SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
	return &SystemPressureEvictionPlugin{systemPressureEnv: systemPressureEnv{dynamicConfig: conf, emitter: metrics.DummyMetrics{}, syncPeriod: time.Second}, detectors: systemPressureDetectors()}
}

func TestSystemWatermarkDiscountedPressure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		free, inactive, slab uint64
		reclaimed, full      float64
		want                 systemPressureResult
	}{
		{"both", 5, 6, 2, 0.25, 0.5, systemPressureResult{fullEviction: true, reclaimedEviction: true}},
		{"reclaimed only", 7, 6, 2, 0.25, 0.5, systemPressureResult{fullEviction: false, reclaimedEviction: true}},
		{"equal", 8, 6, 2, 0.25, 0.5, systemPressureResult{}},
		{"full only", 7, 6, 2, 0.5, 0.25, systemPressureResult{fullEviction: true}},
		{"zero factors", 7, 6, 2, 0, 0, systemPressureResult{fullEviction: true, reclaimedEviction: true}},
		{"unit factors", 7, 6, 2, 1, 1, systemPressureResult{}},
		{"zero reclaimable", 7, 0, 0, 0.25, 0.5, systemPressureResult{fullEviction: true, reclaimedEviction: true}},
		{"fractional below", 7, 5, 0, 0.5, 0.5, systemPressureResult{fullEviction: true, reclaimedEviction: true}},
		{"fractional equal", 7, 6, 0, 0.5, 0.5, systemPressureResult{}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := watermarkTestPlugin()
			c := p.dynamicConfig.GetDynamicConfiguration()
			c.SystemWatermarkReclaimedReclaimableFactor, c.SystemWatermarkFullReclaimableFactor = tc.reclaimed, tc.full
			calls := 0
			p.readSystemWatermark = func() (systemWatermarkSample, error) {
				calls++
				return systemWatermarkSample{
					startedAt: time.Now(), freeBytes: tc.free, totalBytes: 100,
					inactiveFileBytes: &tc.inactive, slabReclaimableBytes: &tc.slab,
				}, nil
			}
			got, err := p.detectSystemWatermarkPressure(c)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, 1, calls, "both levels share one read without a MetricsFetcher")
		})
	}
}

func TestSystemWatermarkLargeCapacity(t *testing.T) {
	t.Parallel()
	const gib = uint64(1 << 30)
	for _, tc := range []struct {
		name      string
		free      uint64
		scale     int64
		minimum   int64
		reclaimed float64
		full      float64
		want      systemPressureResult
	}{
		{"reclaimed only", 7 * gib, 100, 10 * int64(gib), 0.25, 0.5, systemPressureResult{reclaimedEviction: true}},
		{"equal minimum", 8 * gib, 0, 10 * int64(gib), 0.25, 0.5, systemPressureResult{}},
		{"fractional below", 8*gib - 1, 0, 10 * int64(gib), 0.25, 0.5, systemPressureResult{reclaimedEviction: true}},
		{"scale dominates minimum", 7 * gib, 200, 10 * int64(gib), 0.25, 0.5, systemPressureResult{fullEviction: true, reclaimedEviction: true}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := watermarkTestPlugin()
			c := p.dynamicConfig.GetDynamicConfiguration()
			c.SystemFreeMemoryThresholdMinimum = tc.minimum
			c.SystemWatermarkReclaimedReclaimableFactor, c.SystemWatermarkFullReclaimableFactor = tc.reclaimed, tc.full
			p.readSystemWatermark = func() (systemWatermarkSample, error) {
				return systemWatermarkSample{
					startedAt: time.Now(), freeBytes: tc.free, totalBytes: 1000 * gib, watermarkScaleFactor: tc.scale,
					inactiveFileBytes: watermarkTestBytes(6 * gib), slabReclaimableBytes: watermarkTestBytes(2 * gib),
				}, nil
			}
			got, err := p.detectSystemWatermarkPressure(c)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSystemWatermarkMeminfo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memfile := filepath.Join(root, "meminfo")
	require.NoError(t, os.WriteFile(memfile, []byte("MemTotal: 100 kB\nMemFree: 7 kB\nInactive(file): 6 kB\nSReclaimable: 2 kB\n"), 0o600))
	fs, err := procfs.NewFS(root)
	require.NoError(t, err)
	mem, err := fs.Meminfo()
	require.NoError(t, err)
	sample, err := systemWatermarkMeminfo(mem)
	require.NoError(t, err)
	require.Equal(t, uint64(100*1024), sample.totalBytes)
	require.Equal(t, uint64(7*1024), sample.freeBytes)
	require.Equal(t, uint64(6*1024), *sample.inactiveFileBytes)
	require.Equal(t, uint64(2*1024), *sample.slabReclaimableBytes)
	mem.InactiveFile, mem.SReclaimable = nil, watermarkTestBytes(0)
	sample, err = systemWatermarkMeminfo(mem)
	require.NoError(t, err)
	require.Nil(t, sample.inactiveFileBytes)
	require.NotNil(t, sample.slabReclaimableBytes)
	require.Zero(t, *sample.slabReclaimableBytes)
	for _, bad := range []procfs.Meminfo{
		{},
		{MemTotal: watermarkTestBytes(0), MemFree: watermarkTestBytes(0)},
		{MemTotal: watermarkTestBytes(1), MemFree: watermarkTestBytes(2)},
		{MemTotal: watermarkTestBytes(math.MaxUint64), MemFree: watermarkTestBytes(0)},
	} {
		_, err := systemWatermarkMeminfo(bad)
		require.Error(t, err)
	}
	mem.InactiveFile = watermarkTestBytes(math.MaxUint64)
	sample, err = systemWatermarkMeminfo(mem)
	require.NoError(t, err)
	require.Nil(t, sample.inactiveFileBytes, "overflowing optional fields remain unavailable")
}

func TestSystemWatermarkPartialAndInvalidRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		reclaimed, full float64
		inactive, slab  *uint64
		want            systemPressureResult
		bad             bool
	}{
		{"missing for positive", 0.25, 0.5, nil, nil, systemPressureResult{}, true},
		{"full free-only survives", 0.5, 0, nil, nil, systemPressureResult{fullEviction: true}, true},
		{"free-only survives", 0, 0.5, nil, nil, systemPressureResult{fullEviction: false, reclaimedEviction: true}, true},
		{"zero factors ignore missing", 0, 0, nil, nil, systemPressureResult{fullEviction: true, reclaimedEviction: true}, false},
		{"valid zeros", 0.25, 0.5, watermarkTestBytes(0), watermarkTestBytes(0), systemPressureResult{fullEviction: true, reclaimedEviction: true}, false},
		{"sum overflow", 0, 0.5, watermarkTestBytes(math.MaxUint64), watermarkTestBytes(1), systemPressureResult{fullEviction: false, reclaimedEviction: true}, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := watermarkTestPlugin()
			c := p.dynamicConfig.GetDynamicConfiguration()
			c.SystemWatermarkReclaimedReclaimableFactor, c.SystemWatermarkFullReclaimableFactor = tc.reclaimed, tc.full
			p.readSystemWatermark = func() (systemWatermarkSample, error) {
				return systemWatermarkSample{
					startedAt: time.Now(), freeBytes: 7, totalBytes: 100,
					inactiveFileBytes: tc.inactive, slabReclaimableBytes: tc.slab,
				}, nil
			}
			got, err := p.detectSystemWatermarkPressure(c)
			require.Equal(t, tc.bad, err != nil)
			require.Equal(t, tc.want, got)
		})
	}
	for _, sample := range []systemWatermarkSample{
		{startedAt: time.Now(), totalBytes: 0},
		{startedAt: time.Now(), totalBytes: 1, freeBytes: 2},
		{startedAt: time.Now(), totalBytes: 100, watermarkScaleFactor: -1},
		{totalBytes: 100},
		{startedAt: time.Unix(0, 0), totalBytes: 100},
		{startedAt: time.Now().Add(time.Hour), totalBytes: 100},
		{startedAt: time.Now().Add(-time.Hour), totalBytes: 100},
	} {
		p := watermarkTestPlugin()
		p.readSystemWatermark = func() (systemWatermarkSample, error) { return sample, nil }
		got, err := p.detectSystemWatermarkPressure(p.dynamicConfig.GetDynamicConfiguration())
		require.Error(t, err)
		require.Equal(t, systemPressureResult{}, got)
		require.False(t, p.systemWatermarkSampleIsFresh(nil, time.Now()))
	}
	p := watermarkTestPlugin()
	p.watermarkSampleTime = time.Now()
	p.readSystemWatermark = func() (systemWatermarkSample, error) { return systemWatermarkSample{}, fmt.Errorf("read failed") }
	_, err := p.detectSystemWatermarkPressure(p.dynamicConfig.GetDynamicConfiguration())
	require.Error(t, err)
	require.True(t, p.watermarkSampleTime.IsZero())
}

func TestSystemWatermarkLifecycle(t *testing.T) {
	t.Parallel()
	p := watermarkTestPlugin()
	setWatermarkTestSample(p, 0, 100, 0)
	c := p.dynamicConfig.GetDynamicConfiguration()
	var d *systemPressureDetector
	for i := range p.detectors {
		if p.detectors[i].source == "system-watermark" {
			d = &p.detectors[i]
		}
	}
	require.NotNil(t, d)
	_, err := d.collect(context.Background(), p, c)
	require.NoError(t, err)
	require.True(t, d.result.fullEviction)
	first := p.watermarkSampleTime
	_, err = d.collect(context.Background(), p, c)
	require.NoError(t, err)
	require.False(t, p.watermarkSampleTime.Before(first))
	require.True(t, d.result.fullEviction, "normal refresh keeps sustained pressure")
	next := syntax.DeepCopy(c).(*dynamic.Configuration)
	next.SystemWatermarkFullReclaimableFactor = 0.5
	require.True(t, systemDetectionConfigChanged(c, next))
	p.invalidateSystemDetection(c, next)
	require.True(t, p.watermarkSampleTime.IsZero())
	require.False(t, d.result.fullEviction)
	_, err = d.collect(context.Background(), p, c)
	require.NoError(t, err)
	p.watermarkSampleTime = time.Now().Add(-time.Hour)
	require.True(t, d.revalidate(p, c, time.Now()))
	require.False(t, d.result.fullEviction)
	setWatermarkTestSample(p, 100, 100, 0)
	_, err = d.collect(context.Background(), p, c)
	require.NoError(t, err)
	require.False(t, d.result.reclaimedEviction, "recovery clears pressure")
}

func TestSystemWatermarkMetrics(t *testing.T) {
	t.Parallel()
	p := watermarkTestPlugin()
	emitter := &watermarkTestMetrics{values: make(map[string]float64)}
	p.emitter = emitter
	setWatermarkTestSample(p, 7, 100, 0)
	c := p.dynamicConfig.GetDynamicConfiguration()
	c.SystemWatermarkFullReclaimableFactor = 0.5
	result, err := p.detectSystemWatermarkPressure(c)
	require.Error(t, err)
	require.Equal(t, systemPressureResult{reclaimedEviction: true}, result)
	require.Equal(t, float64(7), emitter.values["free_bytes"])
	require.Equal(t, float64(10), emitter.values["threshold_bytes"])
	require.Equal(t, float64(7), emitter.values["reclaimed_available_bytes"])
	require.Equal(t, 0.5, emitter.values["full_factor"])
	require.NotContains(t, emitter.values, "inactive_file_bytes")
	require.NotContains(t, emitter.values, "slab_reclaimable_bytes")
	require.NotContains(t, emitter.values, "full_available_bytes")
}

type watermarkTestMetrics struct {
	metrics.DummyMetrics
	values map[string]float64
}

func (m *watermarkTestMetrics) StoreFloat64(name string, value float64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name == metricsNameSystemWatermarkValue {
		for _, tag := range tags {
			if tag.Key == "metric" {
				m.values[tag.Val] = value
			}
		}
	}
	return nil
}

func TestSystemWatermarkFactorChangeDuringRead(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	p := watermarkTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	p.readSystemWatermark = func() (systemWatermarkSample, error) {
		next := syntax.DeepCopy(conf).(*dynamic.Configuration)
		next.SystemWatermarkFullReclaimableFactor = 0.5
		p.dynamicConfig.SetDynamicConfiguration(next)
		return systemWatermarkSample{startedAt: time.Now(), freeBytes: 0, totalBytes: 100}, nil
	}
	p.detectSystemPressures(context.Background())
	require.False(t, p.evictionTriggered)
	require.False(t, p.reclaimedEvictionTriggered)
	require.True(t, p.detectionTime.IsZero(), "old-factor samples cannot become a new round")
	require.True(t, p.watermarkSampleTime.IsZero())
}

func TestSystemWatermarkUnavailablePreservesOtherPolicySources(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	for _, tc := range []struct {
		op      string
		invalid bool
	}{
		{" || ", false}, {" && ", false}, {" || ", true}, {" && ", true},
	} {
		p := watermarkTestPlugin()
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("system-watermark" + tc.op + "workload-mem-psi")
		conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
		if tc.invalid {
			conf.SystemWatermarkReclaimedReclaimableFactor = -1
			conf.SystemWatermarkFullReclaimableFactor = 0.5
		}
		p.readSystemWatermark = func() (systemWatermarkSample, error) { return systemWatermarkSample{}, os.ErrNotExist }
		p.detectors = append(p.detectors[:0], systemPressureDetector{
			source: "system-watermark", sample: func(_ context.Context, s *SystemPressureEvictionPlugin, c *dynamic.Configuration) (systemPressureResult, error) {
				return s.detectSystemWatermarkPressure(c)
			},
		}, systemPressureDetector{
			source: "workload-mem-psi",
			sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
				return systemPressureResult{fullEviction: true}, nil
			},
		})
		p.detectSystemPressures(context.Background())
		require.Equal(t, tc.op == " || ", p.evictionTriggered)
		require.False(t, p.reclaimedEvictionTriggered)
	}
}

func TestSystemWatermarkInvalidFactors(t *testing.T) {
	t.Parallel()
	for _, factors := range [][2]float64{
		{-1, 0},
		{0, -1},
		{2, 0},
		{0, 2},
		{math.NaN(), 1},
		{0, math.NaN()},
		{math.Inf(-1), 0},
		{0, math.Inf(1)},
		{math.Inf(1), math.Inf(1)},
	} {
		p := watermarkTestPlugin()
		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemWatermarkReclaimedReclaimableFactor, conf.SystemWatermarkFullReclaimableFactor = factors[0], factors[1]
		p.watermarkSampleTime = time.Now()
		p.readSystemWatermark = func() (systemWatermarkSample, error) {
			t.Fatal("invalid factors must not sample")
			return systemWatermarkSample{}, nil
		}
		got, err := p.detectSystemWatermarkPressure(conf)
		require.Error(t, err)
		require.Equal(t, systemPressureResult{}, got)
		require.True(t, p.watermarkSampleTime.IsZero())
	}
}

func TestSystemWatermarkHookInvalidation(t *testing.T) {
	t.Parallel()
	conf, meta := makeConf(), makeMetaServer()
	manager := &systemPolicyHookManager{}
	meta.ConfigurationManager = manager
	p := NewSystemPressureEvictionPlugin(nil, nil, meta, metrics.DummyMetrics{}, conf).(*SystemPressureEvictionPlugin)
	old := conf.GetDynamicConfiguration()
	p.evictionTriggered = true
	p.detectionTime = time.Now()
	next := syntax.DeepCopy(old).(*dynamic.Configuration)
	next.SystemWatermarkReclaimedReclaimableFactor = -1
	next.SystemWatermarkFullReclaimableFactor = 0.5
	require.NoError(t, manager.hooks[0](context.Background(), old, next), "watermark factors must not veto dynamic publication")
	require.False(t, p.evictionTriggered)
	require.True(t, p.detectionTime.IsZero())
}
