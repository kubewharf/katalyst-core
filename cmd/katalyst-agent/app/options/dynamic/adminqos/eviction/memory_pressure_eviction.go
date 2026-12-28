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

	"k8s.io/apimachinery/pkg/api/resource"
	cliflag "k8s.io/component-base/cli/flag"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

// MemoryPressureEvictionOptions is the options of MemoryPressureEviction
type MemoryPressureEvictionOptions struct {
	EnableNumaLevelEviction                       bool
	EnableSystemLevelEviction                     bool
	EnableSystemKubeletMemoryTrend                bool
	EnableSystemWatermarkTrend                    bool
	SystemEvictionPolicy                          string
	SystemReclaimedEvictionPolicy                 string
	SystemKubeletMemoryReserveOverride            string
	SystemKubeletMemoryHardThresholdOverride      string
	NumaVictimMinimumUtilizationThreshold         float64
	NumaFreeBelowWatermarkTimesThreshold          int
	NumaFreeBelowWatermarkTimesReclaimedThreshold int
	NumaFreeConstraintFastEvictionWaitCycle       int
	SystemFreeMemoryThresholdMinimum              string
	SystemWatermarkReclaimedReclaimableFactor     float64
	SystemWatermarkFullReclaimableFactor          float64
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
		SystemEvictionPolicy:                          eviction.DefaultSystemEvictionPolicy,
		SystemReclaimedEvictionPolicy:                 eviction.DefaultSystemReclaimedEvictionPolicy,
		NumaVictimMinimumUtilizationThreshold:         eviction.DefaultNumaVictimMinimumUtilizationThreshold,
		NumaFreeBelowWatermarkTimesThreshold:          eviction.DefaultNumaFreeBelowWatermarkTimesThreshold,
		NumaFreeBelowWatermarkTimesReclaimedThreshold: eviction.DefaultNumaFreeBelowWatermarkTimesReclaimedThreshold,
		NumaFreeConstraintFastEvictionWaitCycle:       eviction.DefaultNumaFreeConstraintFastEvictionWaitCycle,
		SystemFreeMemoryThresholdMinimum:              eviction.DefaultSystemFreeMemoryThresholdMinimum,
		SystemWatermarkReclaimedReclaimableFactor:     0,
		SystemWatermarkFullReclaimableFactor:          0,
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
	fs.StringVar(&o.SystemKubeletMemoryReserveOverride, "eviction-system-kubelet-memory-reserve-override", o.SystemKubeletMemoryReserveOverride,
		"target systemReserved.memory budget: omitted follows kubelet; zero reserves no system memory")
	fs.StringVar(&o.SystemKubeletMemoryHardThresholdOverride, "eviction-system-kubelet-memory-hard-threshold-override", o.SystemKubeletMemoryHardThresholdOverride,
		"override kubelet memory hard threshold with a quantity or percentage; literal 0%/100% are ignored; absolute zero is invalid")
	fs.StringVar(&o.SystemEvictionPolicy, "eviction-system-action-policy", o.SystemEvictionPolicy,
		"full system eviction boolean expression using workload-mem-psi, system-watermark, system-kswapd-steal, kubelet-allocatable-memory, host-memory-psi (opt-in host full-stall signal), &&, || and parentheses; disabled stops full eviction only; empty defaults to workload-mem-psi")
	fs.StringVar(&o.SystemReclaimedEvictionPolicy, "eviction-system-reclaimed-action-policy", o.SystemReclaimedEvictionPolicy,
		"system reclaimed eviction boolean expression using workload-mem-psi, system-watermark, system-kswapd-steal, kubelet-allocatable-memory, &&, || and parentheses; disabled stops reclaimed eviction only; empty defaults to workload-mem-psi || system-watermark")
	fs.BoolVar(&o.EnableSystemLevelEviction, "eviction-enable-system-level", o.EnableSystemLevelEviction,
		"whether to enable system-level eviction")
	fs.BoolVar(&o.EnableSystemKubeletMemoryTrend, "eviction-enable-system-kubelet-memory-trend", o.EnableSystemKubeletMemoryTrend,
		"startup default for kubelet Pod-domain memory trend compensation in System Full; an explicit AQC value overrides it")
	fs.BoolVar(&o.EnableSystemWatermarkTrend, "eviction-enable-system-watermark-trend", o.EnableSystemWatermarkTrend,
		"startup default for system watermark trend compensation in System Full; an explicit AQC value overrides it")
	fs.Float64Var(&o.NumaVictimMinimumUtilizationThreshold, "eviction-numa-victim-minimum-utilization-threshold", o.NumaVictimMinimumUtilizationThreshold,
		"the threshold for the victim's minimum memory utilization on a NUMA node")
	fs.IntVar(&o.NumaFreeBelowWatermarkTimesThreshold, "eviction-numa-free-below-watermark-times-threshold", o.NumaFreeBelowWatermarkTimesThreshold,
		"the threshold for the number of times NUMA's free memory falls below the watermark")
	fs.IntVar(&o.NumaFreeBelowWatermarkTimesReclaimedThreshold, "eviction-numa-free-below-watermark-times-reclaimed-threshold", o.NumaFreeBelowWatermarkTimesReclaimedThreshold,
		"the threshold for the number of times NUMA's free memory of the reclaimed instance falls below the watermark.")
	fs.IntVar(&o.NumaFreeConstraintFastEvictionWaitCycle, "eviction-numa-free-constrained-fast-eviction-wait-cycle", o.NumaFreeConstraintFastEvictionWaitCycle,
		"the waiting cycle when memory is tight and fast eviction is needed.")
	fs.StringVar(&o.SystemFreeMemoryThresholdMinimum, "eviction-system-free-memory-threshold-minimum", o.SystemFreeMemoryThresholdMinimum,
		"minimum discounted available-memory threshold shared by full and reclaimed system watermark eviction; non-negative byte quantity, e.g. 64Gi; does not reserve memory or change kernel watermarks")
	fs.Float64Var(&o.SystemWatermarkReclaimedReclaimableFactor, "eviction-system-watermark-reclaimed-reclaimable-factor", o.SystemWatermarkReclaimedReclaimableFactor,
		"reclaimable memory factor within [0,1] for reclaimed system watermark eviction; zero uses free only")
	fs.Float64Var(&o.SystemWatermarkFullReclaimableFactor, "eviction-system-watermark-full-reclaimable-factor", o.SystemWatermarkFullReclaimableFactor,
		"reclaimable memory factor within [0,1] for full system watermark eviction; independent of the reclaimed factor")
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
	reclaimed, full := o.SystemWatermarkReclaimedReclaimableFactor, o.SystemWatermarkFullReclaimableFactor
	if !(reclaimed >= 0 && reclaimed <= 1 && full >= 0 && full <= 1) {
		return fmt.Errorf("system watermark factors must be within [0,1]: reclaimed=%g full=%g", reclaimed, full)
	}
	c.SystemWatermarkReclaimedReclaimableFactor = o.SystemWatermarkReclaimedReclaimableFactor
	c.SystemWatermarkFullReclaimableFactor = o.SystemWatermarkFullReclaimableFactor
	c.SystemKubeletMemoryHardThresholdOverride = nil
	if o.SystemKubeletMemoryHardThresholdOverride != "" {
		if _, _, err := eviction.ParseKubeletMemoryHardThreshold(o.SystemKubeletMemoryHardThresholdOverride); err != nil {
			return err
		}
		value := o.SystemKubeletMemoryHardThresholdOverride
		c.SystemKubeletMemoryHardThresholdOverride = &value
	}
	c.SystemKubeletMemoryReserveOverride = nil
	if o.SystemKubeletMemoryReserveOverride != "" {
		q, err := resource.ParseQuantity(o.SystemKubeletMemoryReserveOverride)
		if err != nil {
			return fmt.Errorf("invalid kubelet memory reserve: %w", err)
		}
		if _, err := eviction.KubeletMemoryReserveBytes(q); err != nil {
			return err
		}
		c.SystemKubeletMemoryReserveOverride = &q
	}
	policy := o.SystemEvictionPolicy
	if policy == "" {
		policy = eviction.DefaultSystemEvictionPolicy
	}
	if _, err := eviction.ParseSystemEvictionPolicy(policy); err != nil {
		return fmt.Errorf("invalid system action policy: %w", err)
	}
	reclaimedPolicy := o.SystemReclaimedEvictionPolicy
	if reclaimedPolicy == "" {
		reclaimedPolicy = eviction.DefaultSystemReclaimedEvictionPolicy
	}
	if _, err := eviction.ParseSystemReclaimedEvictionPolicy(reclaimedPolicy); err != nil {
		return fmt.Errorf("invalid system reclaimed action policy: %w", err)
	}
	c.SystemEvictionPolicy = &policy
	c.SystemReclaimedEvictionPolicy = &reclaimedPolicy
	c.EnableNumaLevelEviction = o.EnableNumaLevelEviction
	c.EnableSystemLevelEviction = o.EnableSystemLevelEviction
	c.EnableSystemKubeletMemoryTrend = o.EnableSystemKubeletMemoryTrend
	c.EnableSystemWatermarkTrend = o.EnableSystemWatermarkTrend
	c.NumaVictimMinimumUtilizationThreshold = o.NumaVictimMinimumUtilizationThreshold
	c.NumaFreeBelowWatermarkTimesThreshold = o.NumaFreeBelowWatermarkTimesThreshold
	c.NumaFreeBelowWatermarkTimesReclaimedThreshold = o.NumaFreeBelowWatermarkTimesReclaimedThreshold
	c.NumaFreeConstraintFastEvictionWaitCycle = o.NumaFreeConstraintFastEvictionWaitCycle
	quantity, err := resource.ParseQuantity(o.SystemFreeMemoryThresholdMinimum)
	if err != nil {
		return err
	}
	if quantity.Sign() < 0 || quantity.Cmp(*resource.NewQuantity(math.MaxInt64, resource.DecimalSI)) > 0 {
		return fmt.Errorf("system free memory threshold minimum must be non-negative and fit int64 bytes")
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
