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

	"github.com/prometheus/procfs"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

const metricsNameSystemWatermarkValue = "system_watermark_value"

// Values belong to one read, not the MetricStore. Missing reclaimable fields
// remain nil so a valid zero cannot be confused with an unavailable estimate.
type systemWatermarkSample struct {
	startedAt            time.Time
	freeBytes            uint64
	totalBytes           uint64
	inactiveFileBytes    *uint64
	slabReclaimableBytes *uint64
	watermarkScaleFactor int64
}

func systemWatermarkMeminfo(mem procfs.Meminfo) (systemWatermarkSample, error) {
	var sample systemWatermarkSample
	for _, field := range []struct {
		name string
		in   *uint64
		out  *uint64
	}{
		{"MemFree", mem.MemFree, &sample.freeBytes},
		{"MemTotal", mem.MemTotal, &sample.totalBytes},
	} {
		if field.in == nil || *field.in > math.MaxUint64/1024 {
			return systemWatermarkSample{}, fmt.Errorf("missing or overflowing meminfo %s", field.name)
		}
		*field.out = *field.in * 1024
	}
	if sample.totalBytes == 0 || sample.freeBytes > sample.totalBytes {
		return systemWatermarkSample{}, fmt.Errorf("invalid meminfo capacity/free: total=%d free=%d", sample.totalBytes, sample.freeBytes)
	}
	for _, field := range []struct {
		in  *uint64
		out **uint64
	}{
		{mem.InactiveFile, &sample.inactiveFileBytes},
		{mem.SReclaimable, &sample.slabReclaimableBytes},
	} {
		// An unusable reclaimable field must not disable a free-only level.
		if field.in != nil && *field.in <= math.MaxUint64/1024 {
			value := *field.in * 1024
			*field.out = &value
		}
	}
	return sample, nil
}

func (s *SystemPressureEvictionPlugin) systemWatermarkSampleIsFresh(_ *dynamic.Configuration, now time.Time) bool {
	age := now.Sub(s.watermarkSampleTime)
	return !s.watermarkSampleTime.IsZero() && s.watermarkSampleTime.Unix() != 0 && age >= 0 &&
		age <= time.Duration(syncTolerationTurns)*s.syncPeriod
}

func (s *SystemPressureEvictionPlugin) detectSystemWatermarkPressure(conf *dynamic.Configuration) (systemPressureResult, error) {
	s.watermarkSampleTime = time.Time{}
	validFull := false
	defer func() {
		if !validFull {
			s.watermarkTrend = pressureTrend{}
		}
	}()
	reclaimed, full := conf.SystemWatermarkReclaimedReclaimableFactor, conf.SystemWatermarkFullReclaimableFactor
	if !(reclaimed >= 0 && reclaimed <= 1 && full >= 0 && full <= 1) {
		return systemPressureResult{}, fmt.Errorf("system watermark factors must be within [0,1]: reclaimed=%g full=%g", reclaimed, full)
	}
	reader := s.readSystemWatermark
	if reader == nil {
		reader = readSystemWatermark
	}
	sample, err := reader()
	if err != nil {
		return systemPressureResult{}, err
	}
	if sample.totalBytes == 0 || sample.freeBytes > sample.totalBytes || sample.watermarkScaleFactor < 0 || conf.SystemFreeMemoryThresholdMinimum < 0 {
		return systemPressureResult{}, fmt.Errorf("invalid system watermark sample or minimum")
	}
	s.watermarkSampleTime = sample.startedAt
	now := time.Now()
	if !s.systemWatermarkSampleIsFresh(conf, now) {
		s.watermarkSampleTime = time.Time{}
		return systemPressureResult{}, fmt.Errorf("invalid or stale system watermark read")
	}
	threshold := math.Max(float64(conf.SystemFreeMemoryThresholdMinimum), float64(sample.totalBytes)*float64(sample.watermarkScaleFactor)/10000)
	s.emitSystemWatermarkValue("free_bytes", float64(sample.freeBytes))
	s.emitSystemWatermarkValue("total_bytes", float64(sample.totalBytes))
	s.emitSystemWatermarkValue("watermark_scale_factor", float64(sample.watermarkScaleFactor))
	s.emitSystemWatermarkValue("threshold_bytes", threshold)
	s.emitSystemWatermarkValue("minimum_threshold_bytes", float64(conf.SystemFreeMemoryThresholdMinimum))
	s.emitSystemWatermarkValue("scale_threshold_bytes", float64(sample.totalBytes)*float64(sample.watermarkScaleFactor)/10000)
	s.emitSystemWatermarkValue("read_duration_seconds", now.Sub(sample.startedAt).Seconds())
	if sample.inactiveFileBytes != nil {
		s.emitSystemWatermarkValue("inactive_file_bytes", float64(*sample.inactiveFileBytes))
	}
	if sample.slabReclaimableBytes != nil {
		s.emitSystemWatermarkValue("slab_reclaimable_bytes", float64(*sample.slabReclaimableBytes))
	}
	general.Infof("system watermark free=%d total=%d scaleFactor=%d reclaimedFactor=%g fullFactor=%g threshold=%g",
		sample.freeBytes, sample.totalBytes, sample.watermarkScaleFactor, reclaimed, full, threshold)
	var result systemPressureResult
	var errs []error
	reclaimedAvail := "unavailable"
	fullAvail := "unavailable"
	for _, level := range []struct {
		name   string
		factor float64
		hit    *bool
	}{
		{"reclaimed", reclaimed, &result.reclaimedEviction},
		{"full", full, &result.fullEviction},
	} {
		s.emitSystemWatermarkValue(level.name+"_factor", level.factor)
		available, ok := systemWatermarkAvailable(sample, level.factor)
		if !ok {
			errs = append(errs, fmt.Errorf("system watermark %s reclaimable fields missing or overflowing", level.name))
			continue
		}
		if level.name == "reclaimed" {
			reclaimedAvail = fmt.Sprintf("%.0f", available)
		} else {
			fullAvail = fmt.Sprintf("%.0f", available)
			validFull = true
			s.sampleWatermarkForecast(conf, sample, available, threshold, full, now)
		}
		*level.hit = available < threshold
		s.emitSystemWatermarkValue(level.name+"_available_bytes", available)
		s.emitSystemWatermarkValue(level.name+"_available_minus_threshold_bytes", available-threshold)
		general.Infof("system watermark level=%s available=%g hit=%v", level.name, available, *level.hit)
	}
	s.currentSourceDetail = systemPressureSourceDetail{
		raw: fmt.Sprintf("free=%d total=%d reclaimed_avail=%s full_avail=%s scale_factor=%d",
			sample.freeBytes, sample.totalBytes, reclaimedAvail, fullAvail, sample.watermarkScaleFactor),
		threshold: fmt.Sprintf("min=%d scale=%.0f effective=%.0f reclaimed_factor=%g full_factor=%g",
			conf.SystemFreeMemoryThresholdMinimum,
			float64(sample.totalBytes)*float64(sample.watermarkScaleFactor)/10000,
			threshold, reclaimed, full),
		sampleTime: sample.startedAt,
	}
	err = utilerrors.NewAggregate(errs)
	if err != nil {
		general.Errorf("system watermark unavailable estimate: %v", err)
	}
	return result, err
}

func (s *SystemPressureEvictionPlugin) emitSystemWatermarkValue(name string, value float64) {
	_ = s.emitter.StoreFloat64(metricsNameSystemWatermarkValue, value, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "metric", Val: name})
}
