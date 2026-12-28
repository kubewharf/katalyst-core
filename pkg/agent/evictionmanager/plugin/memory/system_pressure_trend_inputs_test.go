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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
)

func hostPSITestConfig() staticconfig.HostMemoryPSIConfiguration {
	return staticconfig.HostMemoryPSIConfiguration{
		MaxAge: 15 * time.Second, MaxGap: 15 * time.Second, Window: 30 * time.Second,
		LowFreeMaxBytes: 32 << 30, LowFreeCapacityFraction: .02, MinFullStallFraction: .01,
		LowAvailableMaxBytes: 64 << 30, LowAvailableCapacityFraction: .05, RequireDirectReclaim: true,
	}
}

func TestHostMemoryPSINeedsLowFreeAndTwoFreshStallIntervals(t *testing.T) {
	t.Parallel()
	cfg := hostPSITestConfig()
	start := time.Unix(6000, 0)
	base := [3]hostMemoryStallSample{}
	for i := range base {
		base[i] = hostMemoryStallSample{
			at:           start.Add(time.Duration(i) * 10 * time.Second),
			fullTotalUS:  uint64(i * 100000),
			freeBytes:    20 * testGiB,
			availBytes:   40 * testGiB,
			totalBytes:   1500 * testGiB,
			pgscanDirect: uint64(i * 100),
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*[3]hostMemoryStallSample)
		want   bool
	}{
		{name: "steady low MemFree low MemAvailable and direct reclaim", want: true},
		{name: "free at limit", change: func(a *[3]hostMemoryStallSample) { a[2].freeBytes = 30 * testGiB }},
		{name: "high MemAvailable blocks trigger despite low MemFree", change: func(a *[3]hostMemoryStallSample) { a[2].availBytes = 1394 * testGiB }},
		{name: "no direct reclaim in first interval blocks trigger", change: func(a *[3]hostMemoryStallSample) { a[1].pgscanDirect = a[0].pgscanDirect }},
		{name: "no direct reclaim in second interval blocks trigger", change: func(a *[3]hostMemoryStallSample) { a[2].pgscanDirect = a[1].pgscanDirect }},
		{name: "direct reclaim counter reset", change: func(a *[3]hostMemoryStallSample) { a[2].pgscanDirect = a[1].pgscanDirect - 1 }},
		{name: "first interval below threshold", change: func(a *[3]hostMemoryStallSample) { a[1].fullTotalUS-- }},
		{name: "second interval below threshold", change: func(a *[3]hostMemoryStallSample) { a[2].fullTotalUS-- }},
		{name: "counter reset", change: func(a *[3]hostMemoryStallSample) { a[1].fullTotalUS = 300000 }},
		{name: "gap", change: func(a *[3]hostMemoryStallSample) { a[2].at = a[1].at.Add(16 * time.Second) }},
		{name: "missing PSI", change: func(a *[3]hostMemoryStallSample) { a[1] = hostMemoryStallSample{} }},
		{name: "duplicate", change: func(a *[3]hostMemoryStallSample) { a[1] = a[0] }},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inputs := base
			if tc.change != nil {
				tc.change(&inputs)
			}
			var h hostMemoryPSIHistory
			for i, sample := range inputs {
				_ = h.observe(sample, sample.at, cfg)
				require.Equal(t, i == 2 && tc.want, h.hit)
			}
			if tc.want {
				last := inputs[2]
				require.True(t, h.fresh(last.at, cfg.MaxAge))
				require.NoError(t, h.observe(last, last.at.Add(time.Second), cfg))
				require.False(t, h.fresh(last.at.Add(cfg.MaxAge), cfg.MaxAge), "duplicate sample must not renew freshness")
				require.Error(t, h.observe(last, last.at.Add(cfg.MaxAge), cfg))
				require.False(t, h.hit)
			}
		})
	}
}

func TestWatermarkTrendRejectsMissingReclaimableFields(t *testing.T) {
	t.Parallel()
	p := watermarkTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.EnableSystemWatermarkTrend = true
	conf.SystemEvictionPolicy = exprPtr("system-watermark")
	conf.SystemWatermarkFullReclaimableFactor = .5
	p.refreshDetectionConfig(conf)
	badMem := systemWatermarkSample{startedAt: time.Now(), freeBytes: 19 * testGiB, totalBytes: 1500 * testGiB}
	p.readSystemWatermark = func() (systemWatermarkSample, error) { return badMem, nil }
	p.watermarkTrend.count = 1
	result, err := p.detectSystemWatermarkPressure(conf)
	require.ErrorContains(t, err, "full reclaimable fields")
	require.False(t, result.fullEviction)
	require.Zero(t, p.watermarkTrend.count)
	freeOnly, ok := systemWatermarkAvailable(badMem, 0)
	require.True(t, ok)
	require.Equal(t, float64(19*testGiB), freeOnly)
}
