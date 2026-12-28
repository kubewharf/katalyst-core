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
	"math"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	cliflag "k8s.io/component-base/cli/flag"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

// MemoryPressureEvictionOptions is the options of MemoryPressureEviction
type MemoryPressureEvictionOptions struct {
	EnableNumaLevelEviction                       bool
	EnableSystemLevelEviction                     bool
	NumaVictimMinimumUtilizationThreshold         float64
	NumaFreeBelowWatermarkTimesThreshold          int
	NumaFreeBelowWatermarkTimesReclaimedThreshold int
	NumaFreeConstraintFastEvictionWaitCycle       int
	NumaSafeAvailableEvictionGateEnabled          bool
	NumaSafeReclaimableFactor                     float64
	NumaSafeAvailableConsecutiveTimes             int
	NumaSafeAvailableFastSamplePeriod             time.Duration
	NumaSafeAvailableNormalSamplePeriod           time.Duration
	SystemFreeMemoryThresholdMinimum              string
	SystemKswapdRateThreshold                     int
	SystemKswapdRateExceedDurationThreshold       int
	NumaEvictionRankingMetrics                    []string
	SystemEvictionRankingMetrics                  []string
	GracePeriod                                   int64
	ReclaimedGracePeriod                          int64
	EnableRSSOveruseEviction                      bool
	RSSOveruseRateThreshold                       float64
	EvictNonReclaimedAnnotationSelector           string
	EvictNonReclaimedLabelSelector                string
}

// NewMemoryPressureEvictionOptions returns a new MemoryPressureEvictionOptions
func NewMemoryPressureEvictionOptions() *MemoryPressureEvictionOptions {
	return &MemoryPressureEvictionOptions{
		EnableNumaLevelEviction:                       eviction.DefaultEnableNumaLevelEviction,
		EnableSystemLevelEviction:                     eviction.DefaultEnableSystemLevelEviction,
		NumaVictimMinimumUtilizationThreshold:         eviction.DefaultNumaVictimMinimumUtilizationThreshold,
		NumaFreeBelowWatermarkTimesThreshold:          eviction.DefaultNumaFreeBelowWatermarkTimesThreshold,
		NumaFreeBelowWatermarkTimesReclaimedThreshold: eviction.DefaultNumaFreeBelowWatermarkTimesReclaimedThreshold,
		NumaFreeConstraintFastEvictionWaitCycle:       eviction.DefaultNumaFreeConstraintFastEvictionWaitCycle,
		NumaSafeAvailableEvictionGateEnabled:          eviction.DefaultNumaSafeAvailableEvictionGateEnabled,
		NumaSafeReclaimableFactor:                     eviction.DefaultNumaSafeReclaimableFactor,
		NumaSafeAvailableConsecutiveTimes:             eviction.DefaultNumaSafeAvailableConsecutiveTimes,
		NumaSafeAvailableFastSamplePeriod:             eviction.DefaultNumaSafeAvailableFastSamplePeriod,
		NumaSafeAvailableNormalSamplePeriod:           eviction.DefaultNumaSafeAvailableNormalSamplePeriod,
		SystemFreeMemoryThresholdMinimum:              eviction.DefaultSystemFreeMemoryThresholdMinimum,
		SystemKswapdRateThreshold:                     eviction.DefaultSystemKswapdRateThreshold,
		SystemKswapdRateExceedDurationThreshold:       eviction.DefaultSystemKswapdRateExceedDurationThreshold,
		NumaEvictionRankingMetrics:                    eviction.DefaultNumaEvictionRankingMetrics,
		SystemEvictionRankingMetrics:                  eviction.DefaultSystemEvictionRankingMetrics,
		GracePeriod:                                   eviction.DefaultGracePeriod,
		ReclaimedGracePeriod:                          eviction.DefaultReclaimedGracePeriod,
		EnableRSSOveruseEviction:                      eviction.DefaultEnableRssOveruseDetection,
		RSSOveruseRateThreshold:                       eviction.DefaultRSSOveruseRateThreshold,
	}
}

// AddFlags parses the flags to MemoryPressureEvictionOptions
func (o *MemoryPressureEvictionOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	fs := fss.FlagSet("eviction-memory-pressure")

	fs.BoolVar(&o.EnableNumaLevelEviction, "eviction-enable-numa-level", o.EnableNumaLevelEviction,
		"whether to enable numa-level eviction")
	fs.BoolVar(&o.EnableSystemLevelEviction, "eviction-enable-system-level", o.EnableSystemLevelEviction,
		"whether to enable system-level eviction")
	fs.Float64Var(&o.NumaVictimMinimumUtilizationThreshold, "eviction-numa-victim-minimum-utilization-threshold", o.NumaVictimMinimumUtilizationThreshold,
		"the threshold for the victim's minimum memory utilization on a NUMA node")
	fs.IntVar(&o.NumaFreeBelowWatermarkTimesThreshold, "eviction-numa-free-below-watermark-times-threshold", o.NumaFreeBelowWatermarkTimesThreshold,
		"the threshold for the number of times NUMA's free memory falls below the watermark")
	fs.IntVar(&o.NumaFreeBelowWatermarkTimesReclaimedThreshold, "eviction-numa-free-below-watermark-times-reclaimed-threshold", o.NumaFreeBelowWatermarkTimesReclaimedThreshold,
		"the threshold for the number of times NUMA's free memory of the reclaimed instance falls below the watermark.")
	fs.IntVar(&o.NumaFreeConstraintFastEvictionWaitCycle, "eviction-numa-free-constrained-fast-eviction-wait-cycle", o.NumaFreeConstraintFastEvictionWaitCycle,
		"the waiting cycle when memory is tight and fast eviction is needed.")
	fs.BoolVar(&o.NumaSafeAvailableEvictionGateEnabled, "eviction-numa-safe-available-gate-enabled", o.NumaSafeAvailableEvictionGateEnabled,
		"whether to gate NUMA low-watermark eviction on binding-domain available memory")
	fs.Float64Var(&o.NumaSafeReclaimableFactor, "eviction-numa-safe-reclaimable-factor", o.NumaSafeReclaimableFactor,
		"fraction of reclaimable pages counted as domain available memory, in [0,1]")
	fs.IntVar(&o.NumaSafeAvailableConsecutiveTimes, "eviction-numa-safe-available-consecutive-times", o.NumaSafeAvailableConsecutiveTimes,
		"consecutive local pressure samples required for reclaimed eviction with the domain gate enabled")
	fs.DurationVar(&o.NumaSafeAvailableFastSamplePeriod, "eviction-numa-safe-available-fast-sample-period", o.NumaSafeAvailableFastSamplePeriod,
		"NUMA memory sampling period while under pressure")
	fs.DurationVar(&o.NumaSafeAvailableNormalSamplePeriod, "eviction-numa-safe-available-normal-sample-period", o.NumaSafeAvailableNormalSamplePeriod,
		"NUMA memory sampling period in steady state")
	fs.StringVar(&o.SystemFreeMemoryThresholdMinimum, "eviction-system-free-memory-threshold-minimum", o.SystemFreeMemoryThresholdMinimum,
		"the minimum of free memory threshold,it should be a string can be parsed to a quantity, e.g. 10Gi,20Ki")
	fs.IntVar(&o.SystemKswapdRateThreshold, "eviction-system-kswapd-rate-threshold", o.SystemKswapdRateThreshold,
		"the threshold for the rate of kswapd reclaiming rate")
	fs.IntVar(&o.SystemKswapdRateExceedDurationThreshold, "eviction-system-kswapd-rate-exceed-duration-threshold", o.SystemKswapdRateExceedDurationThreshold,
		"the threshold for the duration the kswapd reclaiming rate exceeds the threshold")
	fs.StringSliceVar(&o.NumaEvictionRankingMetrics, "eviction-numa-ranking-metrics", o.NumaEvictionRankingMetrics,
		"the metrics used to rank pods for eviction at the NUMA level")
	fs.StringSliceVar(&o.SystemEvictionRankingMetrics, "eviction-system-ranking-metrics", o.SystemEvictionRankingMetrics,
		"the metrics used to rank pods for eviction at the system level")
	fs.Int64Var(&o.GracePeriod, "eviction-memory-grace-period", o.GracePeriod,
		"the grace period of memory pressure eviction")
	fs.Int64Var(&o.ReclaimedGracePeriod, "reclaimed-eviction-memory-grace-period", o.ReclaimedGracePeriod,
		"the grace period of memory pressure reclaimed eviction")
	fs.BoolVar(&o.EnableRSSOveruseEviction, "eviction-enable-rss-overuse", o.EnableRSSOveruseEviction,
		"whether to enable pod-level rss overuse eviction")
	fs.Float64Var(&o.RSSOveruseRateThreshold, "eviction-rss-overuse-rate-threshold", o.RSSOveruseRateThreshold,
		"the threshold for the rate of rss overuse threshold")
	fs.StringVar(&o.EvictNonReclaimedAnnotationSelector, "eviction-memory-non-reclaimed-annotation-selector", o.EvictNonReclaimedAnnotationSelector,
		"the annotation selector used to filter non-reclaimed pods for eviction")
	fs.StringVar(&o.EvictNonReclaimedLabelSelector, "eviction-memory-non-reclaimed-label-selector", o.EvictNonReclaimedLabelSelector,
		"the label selector used to filter non-reclaimed pods for eviction")
}

// ApplyTo applies MemoryPressureEvictionOptions to MemoryPressureEvictionConfiguration
func (o *MemoryPressureEvictionOptions) ApplyTo(c *eviction.MemoryPressureEvictionConfiguration) error {
	if math.IsNaN(o.NumaSafeReclaimableFactor) || math.IsInf(o.NumaSafeReclaimableFactor, 0) ||
		o.NumaSafeReclaimableFactor < 0 || o.NumaSafeReclaimableFactor > 1 {
		return fmt.Errorf("eviction-numa-safe-reclaimable-factor must be finite and in [0,1]")
	}
	if o.NumaSafeAvailableConsecutiveTimes < 1 {
		return fmt.Errorf("eviction-numa-safe-available-consecutive-times must be at least 1")
	}
	if o.NumaSafeAvailableFastSamplePeriod <= 0 || o.NumaSafeAvailableNormalSamplePeriod <= 0 {
		return fmt.Errorf("NUMA safe available sampling periods must be positive")
	}
	c.NumaSafeAvailableEvictionGateEnabled = o.NumaSafeAvailableEvictionGateEnabled
	c.NumaSafeReclaimableFactor = o.NumaSafeReclaimableFactor
	c.NumaSafeAvailableConsecutiveTimes = o.NumaSafeAvailableConsecutiveTimes
	c.NumaSafeAvailableFastSamplePeriod = o.NumaSafeAvailableFastSamplePeriod
	c.NumaSafeAvailableNormalSamplePeriod = o.NumaSafeAvailableNormalSamplePeriod
	c.EnableNumaLevelEviction = o.EnableNumaLevelEviction
	c.EnableSystemLevelEviction = o.EnableSystemLevelEviction
	c.NumaVictimMinimumUtilizationThreshold = o.NumaVictimMinimumUtilizationThreshold
	c.NumaFreeBelowWatermarkTimesThreshold = o.NumaFreeBelowWatermarkTimesThreshold
	c.NumaFreeBelowWatermarkTimesReclaimedThreshold = o.NumaFreeBelowWatermarkTimesReclaimedThreshold
	c.NumaFreeConstraintFastEvictionWaitCycle = o.NumaFreeConstraintFastEvictionWaitCycle
	quantity, err := resource.ParseQuantity(o.SystemFreeMemoryThresholdMinimum)
	if err != nil {
		return err
	}
	c.SystemFreeMemoryThresholdMinimum = quantity.Value()
	c.SystemKswapdRateThreshold = o.SystemKswapdRateThreshold
	c.SystemKswapdRateExceedDurationThreshold = o.SystemKswapdRateExceedDurationThreshold
	c.NumaEvictionRankingMetrics = o.NumaEvictionRankingMetrics
	c.SystemEvictionRankingMetrics = o.SystemEvictionRankingMetrics
	c.GracePeriod = o.GracePeriod
	c.ReclaimedGracePeriod = o.ReclaimedGracePeriod
	c.EnableRSSOveruseEviction = o.EnableRSSOveruseEviction
	c.RSSOveruseRateThreshold = o.RSSOveruseRateThreshold
	c.EvictNonReclaimedAnnotationSelector = o.EvictNonReclaimedAnnotationSelector
	c.EvictNonReclaimedLabelSelector = o.EvictNonReclaimedLabelSelector

	return nil
}
