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
	"math"
	"time"
)

type pressureTrendConfig struct {
	horizon, maxAge, maxGap, window        time.Duration
	minRate, maxBytes, maxCapacityFraction float64
}

// Identity fields are populated by the owning detector. For host samples the
// process lifetime fences host reboots; the factor and scale fence changes in
// how the available bytes and threshold are calculated.
type pressureTrendIdentity struct {
	nodeStart, kubeletStart, podCgroupStart time.Time
	watermarkFactor                         float64
	watermarkScale                          int64
}

type pressureTrendSample struct {
	at                             time.Time
	available, capacity, threshold float64 // bytes
	identity                       pressureTrendIdentity
}

type pressureForecast struct {
	at, expiresAt      time.Time
	rate, compensation float64 // bytes/s and bytes
	hit                bool
}

// A value-only history can be copied by the sampling worker without sharing state.
type pressureTrend struct {
	samples  [3]pressureTrendSample
	count    int
	decision pressureForecast
}

func (h *pressureTrend) observe(sample pressureTrendSample, now time.Time, cfg pressureTrendConfig) pressureForecast {
	age := now.Sub(sample.at)
	if sample.at.IsZero() || age < 0 || age > cfg.maxAge ||
		!(sample.capacity > 0 && sample.capacity <= math.MaxInt64 &&
			sample.available >= 0 && sample.available <= sample.capacity &&
			sample.threshold > 0 && sample.threshold < sample.capacity) {
		*h = pressureTrend{}
		return pressureForecast{}
	}
	if h.count > 0 {
		last := h.samples[h.count-1]
		gap := sample.at.Sub(last.at)
		sameBudget := sample.capacity == last.capacity && sample.threshold == last.threshold && sample.identity == last.identity
		switch {
		case gap < 0 || (gap == 0 && (!sameBudget || sample.available != last.available)):
			*h = pressureTrend{}
			return pressureForecast{}
		case gap == 0:
			// Age is accounted for at first consumption, not on repeated reads.
			return h.decision
		case !sameBudget || gap > cfg.maxGap || sample.available >= last.available:
			*h = pressureTrend{}
		}
	}
	if h.count == len(h.samples) {
		copy(h.samples[:], h.samples[1:])
		h.count--
	}
	h.samples[h.count] = sample
	h.count++
	h.decision = pressureForecast{}
	if h.count != len(h.samples) || sample.at.Sub(h.samples[0].at) > cfg.window {
		return h.decision
	}

	a, b := h.samples[0], h.samples[1]
	r := math.Min((a.available-b.available)/b.at.Sub(a.at).Seconds(),
		(b.available-sample.available)/sample.at.Sub(b.at).Seconds())
	d := pressureForecast{at: sample.at, expiresAt: sample.at.Add(cfg.maxAge), rate: r}
	if r >= cfg.minRate {
		cap := math.Min(cfg.maxBytes, sample.capacity*cfg.maxCapacityFraction)
		d.compensation = math.Min(cap, r*(age.Seconds()+cfg.horizon.Seconds()))
		d.hit = sample.available-d.compensation < sample.threshold
	}
	h.decision = d
	return d
}
