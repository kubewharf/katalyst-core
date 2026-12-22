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

// HostMemoryPSIConfiguration bounds the opt-in host-wide stall signal.
// It does not participate in memory trend compensation or workload PSI.
type HostMemoryPSIConfiguration struct {
	MaxAge, MaxGap, Window                        time.Duration
	LowFreeMaxBytes                               int64
	LowFreeCapacityFraction, MinFullStallFraction float64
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
