/*
Copyright 2022 The Katalyst Authors.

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

package eviction

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/labels"
)

// SystemPressureTrendConfiguration contains the bounds shared by the two
// predictors. The action switches belong to dynamic eviction configuration.
type SystemPressureTrendConfiguration struct {
	KubeletHorizon, WatermarkHorizon time.Duration
	MaxAge, MaxGap, Window           time.Duration
	MinRateBytesPerSecond, MaxBytes  int64
	MaxCapacityFraction              float64
}

// HostMemoryPSIConfiguration bounds the opt-in, Full-only, host-wide stall
// signal. The MemFree gate, MemAvailable gate, and optional direct-reclaim
// check work together as a dual-layer filter so page-cache-heavy nodes without
// real memory pressure do not trigger false positives. It does not participate
// in memory trend compensation or workload PSI.
type HostMemoryPSIConfiguration struct {
	// MaxAge rejects the latest sample if its age exceeds this bound.
	MaxAge time.Duration
	// MaxGap resets the sample history if two consecutive samples are further apart.
	MaxGap time.Duration
	// Window bounds the total elapsed span across the three required samples.
	Window time.Duration
	// LowFreeMaxBytes caps the MemFree threshold: min(LowFreeMaxBytes, MemTotal * LowFreeCapacityFraction).
	LowFreeMaxBytes int64
	// LowFreeCapacityFraction expresses the MemFree gate as a fraction of MemTotal in (0, 1].
	LowFreeCapacityFraction float64
	// MinFullStallFraction is the minimum Δfull_total / Δt required in both consecutive intervals.
	MinFullStallFraction float64
	// LowAvailableMaxBytes caps the MemAvailable threshold: min(LowAvailableMaxBytes, MemTotal * LowAvailableCapacityFraction).
	// Pairing MemAvailable with MemFree prevents clean-page-cache-only false triggers.
	LowAvailableMaxBytes int64
	// LowAvailableCapacityFraction expresses the MemAvailable gate as a fraction of MemTotal in (0, 1].
	LowAvailableCapacityFraction float64
	// RequireDirectReclaim requires Δpgscan_direct > 0 in both consecutive intervals when true.
	RequireDirectReclaim bool
}

// WorkloadMemoryPSIConfiguration bounds dual-domain (root-local and host-global)
// workload-mem-psi gating, leaf self-limit filtering, and anti-dilution aggregation.
//
// The required pressured leaf count is computed as:
//
//	clamp(ceil(eligible * MinPressuredRatio), MinPods, MaxRequiredPods)
//
// and capped at eligible when fewer eligible leaves exist.
type WorkloadMemoryPSIConfiguration struct {
	// RootLowAvailableMaxBytes caps the root-local headroom threshold:
	// min(RootLowAvailableMaxBytes, effectiveRootLimit * RootLowAvailableCapacityFraction).
	RootLowAvailableMaxBytes int64
	// RootLowAvailableCapacityFraction expresses the root-local headroom gate as a fraction of effective root limit in (0, 1].
	RootLowAvailableCapacityFraction float64
	// HostLowAvailableMaxBytes caps the host-global MemAvailable gate:
	// min(HostLowAvailableMaxBytes, MemTotal * HostLowAvailableCapacityFraction).
	HostLowAvailableMaxBytes int64
	// HostLowAvailableCapacityFraction expresses the host-global MemAvailable gate as a fraction of MemTotal in (0, 1].
	HostLowAvailableCapacityFraction float64
	// MinPods is the lower bound on required non-self-limited pressured leaves (clamped to eligible when smaller).
	MinPods int
	// MaxRequiredPods caps the required leaf count so large idle pools cannot dilute real stalls.
	MaxRequiredPods int
	// MinPressuredRatio is the target fraction of eligible leaves that must be stalling before clamping to [MinPods, MaxRequiredPods].
	MinPressuredRatio float64
	// LeafMinSomeStallFraction is the minimum leaf Δsome_total / Δt to count a leaf as stalling.
	LeafMinSomeStallFraction float64
	// LeafMinFullStallFraction is the minimum leaf Δfull_total / Δt to count a leaf as stalling.
	LeafMinFullStallFraction float64
	// LeafSelfLimitUsageFraction excludes a stalling leaf as self-limited when current/effectiveLimit meets or exceeds this value.
	LeafSelfLimitUsageFraction float64
	// MaxLeafErrorFraction is the maximum fraction of leaf read/churn errors tolerated before failing and resetting a root cycle.
	MaxLeafErrorFraction float64
}

// DefaultWorkloadMemoryPSIConfiguration returns safe defaults for dual-domain
// workload-mem-psi detection.
func DefaultWorkloadMemoryPSIConfiguration() WorkloadMemoryPSIConfiguration {
	return WorkloadMemoryPSIConfiguration{
		RootLowAvailableMaxBytes:         32 << 30,
		RootLowAvailableCapacityFraction: 0.05,
		HostLowAvailableMaxBytes:         64 << 30,
		HostLowAvailableCapacityFraction: 0.05,
		MinPods:                          3,
		MaxRequiredPods:                  10,
		MinPressuredRatio:                0.05,
		LeafMinSomeStallFraction:         0.02,
		LeafMinFullStallFraction:         0.01,
		LeafSelfLimitUsageFraction:       0.95,
		MaxLeafErrorFraction:             0.10,
	}
}

// ValidateSamplingPeriod checks that two stall intervals can fit the PSI window.
// The sliding sampler also spends time collecting each round, so equality leaves no margin.
func (c HostMemoryPSIConfiguration) ValidateSamplingPeriod(period time.Duration) error {
	if period <= 0 || c.Window <= 0 || period >= c.MaxGap || period > (c.Window-1)/2 {
		return fmt.Errorf("system pressure sync period %s must be positive and below host memory PSI max gap %s, with two periods below window %s", period, c.MaxGap, c.Window)
	}
	return nil
}

// MemoryPressureEvictionConfiguration is the config of MemoryPressureEviction
type MemoryPressureEvictionConfiguration struct {
	RSSOveruseEvictionFilter         labels.Set
	SystemPressureSyncPeriod         int
	SystemPressureUseWholePodRanking bool
	SystemPressureTrend              SystemPressureTrendConfiguration
	HostMemoryPSI                    HostMemoryPSIConfiguration
	WorkloadMemoryPSI                WorkloadMemoryPSIConfiguration
	KubeletMemorySampleMaxAge        time.Duration
	SystemPressureCoolDownPeriod     int
	// WorkloadPaths contains normalized, non-overlapping absolute PSI roots.
	WorkloadPaths            []string
	MemPressureSomeThreshold int
	MemPressureFullThreshold int
	MemPressureDuration      int
}

// NewMemoryPressureEvictionPluginConfiguration returns a new MemoryPressureEvictionConfiguration
func NewMemoryPressureEvictionPluginConfiguration() *MemoryPressureEvictionConfiguration {
	return &MemoryPressureEvictionConfiguration{}
}
