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
	"fmt"
	"math"
	"time"

	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
)

// One host read pairs the cumulative PSI full counter with physical headroom,
// MemAvailable, and direct reclaim activity.
type hostMemoryStallSample struct {
	at                                                           time.Time
	fullTotalUS, freeBytes, availBytes, totalBytes, pgscanDirect uint64
}

type hostMemoryPSIHistory struct {
	samples [3]hostMemoryStallSample
	count   int
	hit     bool
}

func (s *SystemPressureEvictionPlugin) sampleHostMemoryPSI() (bool, error) {
	// AQC can select host PSI after startup. Report an impossible cadence
	// through the detector's existing error path without blocking other sources.
	if err := s.hostPSIConfig.ValidateSamplingPeriod(s.syncPeriod); err != nil {
		return false, err
	}
	read := s.readHostMemoryStall
	if read == nil {
		read = readSystemHostMemoryStall
	}
	sample := read()
	err := s.hostMemoryPSI.observe(sample, time.Now(), s.hostPSIConfig)
	lowFree := math.Min(float64(s.hostPSIConfig.LowFreeMaxBytes), float64(sample.totalBytes)*s.hostPSIConfig.LowFreeCapacityFraction)
	lowAvail := math.Min(float64(s.hostPSIConfig.LowAvailableMaxBytes), float64(sample.totalBytes)*s.hostPSIConfig.LowAvailableCapacityFraction)
	frac01, frac12 := -1.0, -1.0
	var directD01, directD12 uint64
	if s.hostMemoryPSI.count == len(s.hostMemoryPSI.samples) {
		frac01 = memoryStallFraction(s.hostMemoryPSI.samples[0], s.hostMemoryPSI.samples[1])
		frac12 = memoryStallFraction(s.hostMemoryPSI.samples[1], s.hostMemoryPSI.samples[2])
		directD01 = s.hostMemoryPSI.samples[1].pgscanDirect - s.hostMemoryPSI.samples[0].pgscanDirect
		directD12 = s.hostMemoryPSI.samples[2].pgscanDirect - s.hostMemoryPSI.samples[1].pgscanDirect
	}
	s.currentSourceDetail = systemPressureSourceDetail{
		raw: fmt.Sprintf("free=%d avail=%d total=%d samples=%d stall_frac_01=%.4f stall_frac_12=%.4f pgscan_direct_d01=%d pgscan_direct_d12=%d",
			sample.freeBytes, sample.availBytes, sample.totalBytes, s.hostMemoryPSI.count, frac01, frac12, directD01, directD12),
		threshold: fmt.Sprintf("low_free=%.0f low_avail=%.0f min_full_stall=%.4f require_direct_reclaim=%t window=%s",
			lowFree, lowAvail, s.hostPSIConfig.MinFullStallFraction, s.hostPSIConfig.RequireDirectReclaim, s.hostPSIConfig.Window),
		sampleTime: sample.at,
	}
	return s.hostMemoryPSI.hit, err
}

func (h *hostMemoryPSIHistory) fresh(now time.Time, maxAge time.Duration) bool {
	if h.count == 0 {
		return false
	}
	age := now.Sub(h.samples[h.count-1].at)
	return age >= 0 && age < maxAge
}

// observe applies the multi-layer host-wide memory stall gate. It only sets hit
// when all of the following hold across 3 monotonic samples:
//  1. Samples span at most cfg.Window with consecutive gaps <= cfg.MaxGap,
//     constant MemTotal, and non-decreasing PSI/pgscan counters.
//  2. Latest MemFree < min(LowFreeMaxBytes, MemTotal*LowFreeCapacityFraction).
//  3. Latest MemAvailable < min(LowAvailableMaxBytes, MemTotal*LowAvailableCapacityFraction)
//     (when both are positive), filtering out page-cache-only drops.
//  4. When RequireDirectReclaim is true, Δpgscan_direct > 0 in both intervals.
//  5. Δfull_total / Δt is within [MinFullStallFraction, 1] in both intervals.
func (h *hostMemoryPSIHistory) observe(sample hostMemoryStallSample, now time.Time, cfg staticconfig.HostMemoryPSIConfiguration) error {
	if sample.at.IsZero() || now.Before(sample.at) || !now.Before(sample.at.Add(cfg.MaxAge)) ||
		sample.totalBytes == 0 || sample.freeBytes > sample.totalBytes || sample.availBytes > sample.totalBytes {
		*h = hostMemoryPSIHistory{}
		return fmt.Errorf("host memory PSI sample unavailable")
	}
	if h.count > 0 {
		last := h.samples[h.count-1]
		gap := sample.at.Sub(last.at)
		switch {
		case gap < 0 || (gap == 0 && sample != last):
			*h = hostMemoryPSIHistory{}
			return fmt.Errorf("host memory PSI sample time is inconsistent")
		case gap == 0:
			return nil // Re-reading one observation does not create another interval.
		case gap > cfg.MaxGap || sample.totalBytes != last.totalBytes ||
			sample.fullTotalUS < last.fullTotalUS || sample.pgscanDirect < last.pgscanDirect:
			*h = hostMemoryPSIHistory{}
		}
	}
	if h.count == len(h.samples) {
		copy(h.samples[:], h.samples[1:])
		h.count--
	}
	h.samples[h.count] = sample
	h.count++
	h.hit = false
	if h.count != len(h.samples) || sample.at.Sub(h.samples[0].at) > cfg.Window ||
		float64(sample.freeBytes) >= math.Min(float64(cfg.LowFreeMaxBytes), float64(sample.totalBytes)*cfg.LowFreeCapacityFraction) {
		return nil
	}
	if cfg.LowAvailableMaxBytes > 0 && cfg.LowAvailableCapacityFraction > 0 &&
		float64(sample.availBytes) >= math.Min(float64(cfg.LowAvailableMaxBytes), float64(sample.totalBytes)*cfg.LowAvailableCapacityFraction) {
		return nil
	}
	if cfg.RequireDirectReclaim &&
		(h.samples[1].pgscanDirect <= h.samples[0].pgscanDirect || sample.pgscanDirect <= h.samples[1].pgscanDirect) {
		return nil
	}
	if memoryStallInterval(h.samples[0], h.samples[1], cfg.MinFullStallFraction) && memoryStallInterval(h.samples[1], sample, cfg.MinFullStallFraction) {
		h.hit = true
	}
	return nil
}

func memoryStallFraction(a, b hostMemoryStallSample) float64 {
	seconds := b.at.Sub(a.at).Seconds()
	if seconds <= 0 || b.fullTotalUS < a.fullTotalUS {
		return -1
	}
	return float64(b.fullTotalUS-a.fullTotalUS) / (seconds * 1e6)
}

func memoryStallInterval(a, b hostMemoryStallSample, minFraction float64) bool {
	fraction := memoryStallFraction(a, b)
	return fraction >= minFraction && fraction <= 1
}
