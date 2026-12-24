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
)

func TestSystemWatermarkHeadroomMetrics(t *testing.T) {
	t.Parallel()
	const gib = uint64(1 << 30)
	for _, free := range []uint64{31*gib - 1, 31 * gib, 31*gib + 1} {
		p := watermarkTestPlugin()
		c := p.dynamicConfig.GetDynamicConfiguration()
		c.SystemFreeMemoryThresholdMinimum = 32 * int64(gib)
		c.SystemWatermarkReclaimedReclaimableFactor = 0
		c.SystemWatermarkFullReclaimableFactor = 0.5
		emitter := &watermarkTestMetrics{values: make(map[string]float64)}
		p.emitter = emitter
		p.readSystemWatermark = func() (systemWatermarkSample, error) {
			return systemWatermarkSample{
				startedAt: time.Now(), freeBytes: free, totalBytes: 1000 * gib,
				watermarkScaleFactor: 200, inactiveFileBytes: watermarkTestBytes(2 * gib), slabReclaimableBytes: watermarkTestBytes(0),
			}, nil
		}
		result, err := p.detectSystemWatermarkPressure(c)
		require.NoError(t, err)
		require.True(t, result.reclaimedEviction)
		require.Equal(t, free < 31*gib, result.fullEviction)
		require.Equal(t, float64(32*gib), emitter.values["minimum_threshold_bytes"])
		require.Equal(t, float64(20*gib), emitter.values["scale_threshold_bytes"])
		require.Contains(t, emitter.values, "full_available_minus_threshold_bytes")
		require.Equal(t, float64(free)-float64(31*gib), emitter.values["full_available_minus_threshold_bytes"])
		require.Equal(t, float64(free)-float64(32*gib), emitter.values["reclaimed_available_minus_threshold_bytes"])
	}
}

// This is a sampled decision replay, not an estimate of unobserved timestamps
// or evidence that ranking, stopping and physical memory release succeeded.
func TestSystemWatermarkHeadroomSampleReplay(t *testing.T) {
	t.Parallel()
	const gib = uint64(1 << 30)
	for _, minimum := range []int64{0, 32, 64, 96} {
		p := watermarkTestPlugin()
		c := p.dynamicConfig.GetDynamicConfiguration()
		c.SystemFreeMemoryThresholdMinimum = minimum * int64(gib)
		c.SystemWatermarkReclaimedReclaimableFactor = 0
		c.SystemWatermarkFullReclaimableFactor = 0.5
		// Only these two fields are available in this historical log sample.
		// With factors 0 and 0.5 they can reconstruct free and reclaimable sum.
		free := uint64(18971582464)
		reclaimable := uint64(2 * (25724899328 - 18971582464))
		p.readSystemWatermark = func() (systemWatermarkSample, error) {
			return systemWatermarkSample{
				startedAt: time.Now(), freeBytes: free,
				totalBytes: 1584612544 * 1024, watermarkScaleFactor: 133,
				inactiveFileBytes: &reclaimable, slabReclaimableBytes: watermarkTestBytes(0),
			}, nil
		}
		result, err := p.detectSystemWatermarkPressure(c)
		require.NoError(t, err)
		require.Equal(t, minimum >= 32, result.fullEviction)
		require.True(t, result.reclaimedEviction)
	}
}
