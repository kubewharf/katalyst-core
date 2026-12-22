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
)

const testGiB = 1 << 30

func TestPressureTrendSnapshotDoesNotAgeIntoHit(t *testing.T) {
	t.Parallel()
	start := time.Unix(1000, 0)
	cfg := pressureTrendConfig{
		horizon: 30 * time.Second, maxAge: 15 * time.Second, maxGap: 15 * time.Second,
		window: 30 * time.Second, minRate: testGiB / 4, maxBytes: 32 * testGiB, maxCapacityFraction: .025,
	}
	var history pressureTrend
	var result pressureForecast
	for i, available := range []float64{26, 21, 16} {
		sample := pressureTrendSample{at: start.Add(time.Duration(i*10) * time.Second), available: available * testGiB, capacity: 1400 * testGiB, threshold: 5 * testGiB}
		result = history.observe(sample, sample.at, cfg)
		if i < 2 && result.hit {
			t.Fatal("fewer than three samples triggered")
		}
	}
	if !result.hit || result.compensation != 15*testGiB || result.rate != testGiB/2 {
		t.Fatalf("forecast = %+v; want a hit with 15 GiB compensation at 512 MiB/s", result)
	}
	latest := history.samples[2]
	if again := history.observe(latest, latest.at.Add(10*time.Second), cfg); again != result {
		t.Fatalf("duplicate sample changed decision: before %+v after %+v", result, again)
	}
	if expired := history.observe(latest, latest.at.Add(16*time.Second), cfg); expired.hit || history.count != 0 {
		t.Fatalf("expired forecast remained usable: %+v", expired)
	}
}

func TestPressureTrendDuplicateCannotPromoteNonHit(t *testing.T) {
	t.Parallel()
	start := time.Unix(1500, 0)
	cfg := pressureTrendConfig{
		horizon: 30 * time.Second, maxAge: 15 * time.Second, maxGap: 15 * time.Second,
		window: 30 * time.Second, minRate: testGiB / 4, maxBytes: 32 * testGiB, maxCapacityFraction: .025,
	}
	var history pressureTrend
	for i, available := range []float64{33, 28, 23} {
		s := pressureTrendSample{
			at: start.Add(time.Duration(i*10) * time.Second), available: available * testGiB,
			capacity: 1400 * testGiB, threshold: 5 * testGiB,
		}
		history.observe(s, s.at, cfg)
	}
	// At first consumption the predicted value is 8 GiB. Recomputing on the
	// same sample 10 seconds later would lower it to 3 GiB and create a false hit.
	latest := history.samples[2]
	first := history.decision
	if first.hit || first.compensation != 15*testGiB {
		t.Fatalf("unexpected first decision: %+v", first)
	}
	if duplicate := history.observe(latest, latest.at.Add(10*time.Second), cfg); duplicate != first {
		t.Fatalf("duplicate promoted or extended the initial decision: %+v", duplicate)
	}
}

func TestPressureTrendResetsDiscontinuities(t *testing.T) {
	t.Parallel()
	start := time.Unix(2000, 0)
	cfg := pressureTrendConfig{
		horizon: 30 * time.Second, maxAge: 15 * time.Second, maxGap: 15 * time.Second,
		window: 30 * time.Second, minRate: testGiB / 4, maxBytes: 32 * testGiB, maxCapacityFraction: .025,
	}
	for _, tc := range []struct {
		name   string
		change func(pressureTrendSample) pressureTrendSample
		count  int
	}{
		{"duplicate conflict", func(p pressureTrendSample) pressureTrendSample { p.available--; return p }, 0},
		{"time reversal", func(p pressureTrendSample) pressureTrendSample { p.at = p.at.Add(-time.Second); return p }, 0},
		{"gap", func(p pressureTrendSample) pressureTrendSample { p.at = p.at.Add(16 * time.Second); return p }, 1},
		{"capacity change", func(p pressureTrendSample) pressureTrendSample { p.at = p.at.Add(time.Second); p.capacity++; return p }, 1},
		{"identity change", func(p pressureTrendSample) pressureTrendSample {
			p.at = p.at.Add(time.Second)
			p.identity.kubeletStart = start
			return p
		}, 1},
		{"recovery", func(p pressureTrendSample) pressureTrendSample { p.at = p.at.Add(time.Second); p.available++; return p }, 1},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var history pressureTrend
			for i, available := range []float64{26, 21, 16} {
				s := pressureTrendSample{at: start.Add(time.Duration(i*10) * time.Second), available: available * testGiB, capacity: 1400 * testGiB, threshold: 5 * testGiB}
				history.observe(s, s.at, cfg)
			}
			next := tc.change(history.samples[2])
			if got := history.observe(next, next.at, cfg); got.hit || history.count != tc.count {
				t.Fatalf("forecast=%+v, sample count=%d, want no hit and count=%d", got, history.count, tc.count)
			}
		})
	}
}

func TestPressureTrendConservativeRateAndCapacityCap(t *testing.T) {
	t.Parallel()
	start := time.Unix(3000, 0)
	cases := []struct {
		name                       string
		values                     [3]float64
		capacity                   float64
		wantRate, wantCompensation float64
		wantHit                    bool
	}{
		{"slow interval vetoes steep drop", [3]float64{41, 40, 10}, 1400, .1, 0, false},
		{"capacity cap", [3]float64{110, 60, 10}, 200, 5, 5, false},
		{"absolute cap", [3]float64{110, 60, 10}, 1500, 5, 32, true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := pressureTrendConfig{
				horizon: 30 * time.Second, maxAge: 15 * time.Second, maxGap: 15 * time.Second,
				window: 30 * time.Second, minRate: testGiB / 4, maxBytes: 32 * testGiB, maxCapacityFraction: .025,
			}
			var history pressureTrend
			var got pressureForecast
			for i, available := range tc.values {
				s := pressureTrendSample{at: start.Add(time.Duration(i*10) * time.Second), available: available * testGiB, capacity: tc.capacity * testGiB, threshold: 5 * testGiB}
				got = history.observe(s, s.at, cfg)
			}
			if got.hit != tc.wantHit || got.rate != tc.wantRate*testGiB || got.compensation != tc.wantCompensation*testGiB {
				t.Fatalf("forecast = %+v, want hit %t, rate %g, compensation %g", got, tc.wantHit, tc.wantRate, tc.wantCompensation)
			}
		})
	}
}
