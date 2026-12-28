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
	"time"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func fullPolicyUsesSource(p *systemPressurePolicy, source string) bool {
	for _, name := range p.expr.Sources() {
		if name == source {
			return true
		}
	}
	return false
}

func (s *SystemPressureEvictionPlugin) sampleKubeletForecast(conf *dynamic.Configuration, obs *kubeletMemoryObservation, now time.Time) {
	// Summary can omit the kubelet system container. Node and Pods cgroup
	// identity are required; a kubelet start time, when present, also fences history.
	if obs == nil || !conf.EnableSystemKubeletMemoryTrend || !fullPolicyUsesSource(&s.evictionPolicy, evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory) ||
		obs.PodCgroupStartTime.IsZero() {
		s.kubeletTrend = pressureTrend{}
		return
	}
	maxAge := s.kubeletMemorySampleMaxAge
	if maxAge <= 0 {
		maxAge = time.Duration(syncTolerationTurns) * s.syncPeriod
	}
	s.kubeletTrend.observe(kubeletTrendSample(obs), now, pressureTrendBounds(s.trendConfig, s.trendConfig.KubeletHorizon, maxAge))
}

func kubeletTrendSample(obs *kubeletMemoryObservation) pressureTrendSample {
	return pressureTrendSample{
		at: obs.SampleTime, available: float64(obs.Available), capacity: float64(obs.Capacity), threshold: float64(obs.Threshold),
		identity: pressureTrendIdentity{nodeStart: obs.NodeStartTime, kubeletStart: obs.KubeletStartTime, podCgroupStart: obs.PodCgroupStartTime},
	}
}

func (s *SystemPressureEvictionPlugin) sampleWatermarkForecast(conf *dynamic.Configuration, sample systemWatermarkSample, available, threshold, factor float64, now time.Time) {
	if !conf.EnableSystemWatermarkTrend || !fullPolicyUsesSource(&s.evictionPolicy, evictionconfig.SystemEvictionTriggerSystemWatermark) {
		s.watermarkTrend = pressureTrend{}
		return
	}
	bounds := pressureTrendBounds(s.trendConfig, s.trendConfig.WatermarkHorizon, time.Duration(syncTolerationTurns)*s.syncPeriod)
	s.watermarkTrend.observe(pressureTrendSample{
		at: sample.startedAt, available: available, capacity: float64(sample.totalBytes), threshold: threshold,
		identity: pressureTrendIdentity{watermarkFactor: factor, watermarkScale: sample.watermarkScaleFactor},
	}, now, bounds)
}

func (f pressureForecast) active(now time.Time) bool {
	return f.hit && !now.Before(f.at) && now.Before(f.expiresAt)
}

// A compensation applies only to the sample from which it was computed.
// Revalidation may revoke it but never computes a new one outside sampling.
func (s *SystemPressureEvictionPlugin) forecastValid(d *systemPressureDetector, now time.Time) bool {
	if !d.forecast.active(now) {
		return false
	}
	if d.source != evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory {
		return true
	}
	obs, err := s.kubeletMemoryObservation(s.detectionConfig, now)
	return err == nil && s.kubeletForecastMatches(obs)
}

func (s *SystemPressureEvictionPlugin) kubeletForecastMatches(obs *kubeletMemoryObservation) bool {
	samples := &s.kubeletTrend.samples
	return obs != nil && s.kubeletTrend.count == len(samples) && kubeletTrendSample(obs) == samples[len(samples)-1]
}

func (s *SystemPressureEvictionPlugin) emitSystemPressureForecasts(now time.Time) {
	for i := range s.detectors {
		d := &s.detectors[i]
		if !s.forecastValid(d, now) {
			continue
		}
		tags := []metrics.MetricTag{{Key: metricsTagKeySource, Val: d.source}, {Key: "reason", Val: "trend"}}
		_ = s.emitter.StoreInt64("system_pressure_forecast_hit_count", 1, metrics.MetricTypeNameCount, tags...)
		_ = s.emitter.StoreFloat64("system_pressure_forecast_rate_bytes_per_second", d.forecast.rate, metrics.MetricTypeNameRaw, tags...)
	}
}
