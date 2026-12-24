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
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	evictionapi "k8s.io/kubernetes/pkg/kubelet/eviction/api"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	kubeletmetric "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/kubelet"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

const (
	metricsNameKubeletMemoryConfigError     = "kubelet_memory_config_error"
	metricsNameSystemKubeletMemorySampleAge = "system_kubelet_memory_sample_age_seconds"
	metricsNameSystemKubeletMemoryState     = "system_kubelet_memory_state"
	metricsNameSystemKubeletMemoryRaw       = "system_kubelet_memory_raw"
	metricsTagKeyState                      = "state"
	metricsTagKeyReserveSource              = "reserve_source"
	metricsTagKeyThresholdSource            = "threshold_source"

	kubeletMemorySourceKubelet    = "kubelet"
	kubeletMemorySourceCustom     = "custom"
	kubeletMemoryStateValid       = "valid"
	kubeletMemoryStateUnavailable = "unavailable"
	kubeletMemoryStateDisabled    = "disabled"

	metricsTagValueKubeletAvailableBytes               = "available_bytes"
	metricsTagValueKubeletCapacityBytes                = "capacity_bytes"
	metricsTagValueKubeletEffectiveReserveBytes        = "effective_reserve_bytes"
	metricsTagValueKubeletEffectiveThresholdBytes      = "effective_threshold_bytes"
	metricsTagValueKubeletAvailableMinusThresholdBytes = "available_minus_threshold_bytes"
)

var (
	errKubeletMemoryStale  = errors.New("stale kubelet Pod-domain sample")
	errKubeletMemoryConfig = errors.New("kubelet memory configuration unavailable")
)

// kubeletSampleFutureSkewTolerance tolerates small wall-clock skew between
// kubelet's /stats/summary timestamp and the agent's local clock while still
// rejecting implausibly far-future timestamps.
const kubeletSampleFutureSkewTolerance = 2 * time.Second

type kubeletMemoryObservation struct {
	NodeStartTime, KubeletStartTime, PodCgroupStartTime, SampleTime time.Time
	Available, Capacity, Reserve, Threshold                         int64
	KubeletReserve                                                  int64
	ReserveSource, ThresholdSource                                  string
}

// Configuration I/O is prepared before taking the detection lock. Decision
// consumers only read the configuration adopted by the last detection round.
// A file-backed fetcher does not see kubelet startup overrides to evictionHard.
func (s *SystemPressureEvictionPlugin) prepareKubeletMemoryConfig(ctx context.Context, conf *dynamic.Configuration) (*native.KubeletConfiguration, error) {
	if !kubeletMemoryConfigRequired(conf) {
		return nil, nil
	}
	if s.metaServer.KubeletConfigFetcher == nil {
		return nil, fmt.Errorf("%w: fetcher unavailable", errKubeletMemoryConfig)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	config, err := s.metaServer.GetKubeletConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errKubeletMemoryConfig, err)
	}
	if config == nil {
		return nil, errKubeletMemoryConfig
	}
	return config, nil
}

func kubeletMemoryConfigRequired(conf *dynamic.Configuration) bool {
	if !systemDetectionSources(conf).Has(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory) {
		return false
	}
	if conf.SystemKubeletMemoryReserveOverride != nil {
		if _, err := evictionconfig.KubeletMemoryReserveBytes(*conf.SystemKubeletMemoryReserveOverride); err != nil {
			return false
		}
	}
	if conf.SystemKubeletMemoryHardThresholdOverride != nil {
		if _, ignored, err := evictionconfig.ParseKubeletMemoryHardThreshold(*conf.SystemKubeletMemoryHardThresholdOverride); err != nil || ignored {
			return false
		}
	}
	return conf.SystemKubeletMemoryReserveOverride != nil || conf.SystemKubeletMemoryHardThresholdOverride == nil
}

// A custom budget can only translate a configuration matching the actual Pod
// limit. Following the actual Pod budget does not require reservation metadata.
func kubeletSystemReservedMemory(snapshot *kubeletmetric.MemoryPressureSnapshot, c *native.KubeletConfiguration) (int64, error) {
	if c == nil {
		return 0, errKubeletMemoryConfig
	}
	var systemReserved, kubeReserved int64
	for _, v := range []struct {
		raw map[string]string
		out *int64
	}{{c.SystemReserved, &systemReserved}, {c.KubeReserved, &kubeReserved}} {
		if raw, ok := v.raw["memory"]; ok {
			q, err := resource.ParseQuantity(raw)
			if err != nil {
				return 0, fmt.Errorf("%w: invalid memory reservation: %v", errKubeletMemoryConfig, err)
			}
			bytes, err := evictionconfig.KubeletMemoryReserveBytes(q)
			if err != nil {
				return 0, fmt.Errorf("%w: %v", errKubeletMemoryConfig, err)
			}
			*v.out = bytes
		}
	}
	capacity := snapshot.NodeCapacityBytes
	if capacity <= 0 || systemReserved >= capacity || kubeReserved >= capacity-systemReserved {
		return 0, fmt.Errorf("%w: invalid node capacity or reservation: nodeCapacity=%d systemReserved=%d kubeReserved=%d",
			errKubeletMemoryConfig, capacity, systemReserved, kubeReserved)
	}
	budget := capacity - systemReserved - kubeReserved
	pageSize := int64(os.Getpagesize())
	roundedDown := budget - budget%pageSize
	roundedUp := roundedDown
	if budget%pageSize != 0 && roundedDown <= math.MaxInt64-pageSize {
		roundedUp += pageSize
	}
	if snapshot.CapacityBytes != budget && snapshot.CapacityBytes != roundedDown && snapshot.CapacityBytes != roundedUp {
		return 0, fmt.Errorf("%w: configuration does not match actual Pod-domain capacity: nodeCapacity=%d podCapacity=%d systemReserved=%d kubeReserved=%d expectedBudget=%d diff=%d pageSize=%d",
			errKubeletMemoryConfig, capacity, snapshot.CapacityBytes, systemReserved, kubeReserved, budget, snapshot.CapacityBytes-budget, pageSize)
	}
	return systemReserved, nil
}

func (s *SystemPressureEvictionPlugin) kubeletMemoryObservation(conf *dynamic.Configuration, now time.Time) (*kubeletMemoryObservation, error) {
	raw := s.metaServer.MetricsFetcher.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey)
	snapshot, _ := raw.(*kubeletmetric.MemoryPressureSnapshot)
	return s.kubeletMemoryObservationFromSnapshot(snapshot, conf, now)
}

func (s *SystemPressureEvictionPlugin) kubeletMemoryObservationFromSnapshot(snapshot *kubeletmetric.MemoryPressureSnapshot, conf *dynamic.Configuration, now time.Time) (*kubeletMemoryObservation, error) {
	var override *evictionapi.ThresholdValue
	if conf.SystemKubeletMemoryHardThresholdOverride != nil {
		value, ignored, err := evictionconfig.ParseKubeletMemoryHardThreshold(*conf.SystemKubeletMemoryHardThresholdOverride)
		if err != nil || ignored {
			return nil, err
		}
		override = &value
	}
	var targetReserve *int64
	if conf.SystemKubeletMemoryReserveOverride != nil {
		value, err := evictionconfig.KubeletMemoryReserveBytes(*conf.SystemKubeletMemoryReserveOverride)
		if err != nil {
			return nil, err
		}
		targetReserve = &value
	}
	if snapshot == nil {
		return nil, fmt.Errorf("kubelet memory snapshot unavailable")
	}
	maxAge := s.kubeletMemorySampleMaxAge
	if maxAge <= 0 {
		// Legacy manually constructed plugins retain their former bound.
		maxAge = time.Duration(syncTolerationTurns) * s.syncPeriod
	}
	if snapshot.NodeStartTime.IsZero() || snapshot.NodeStartTime.After(snapshot.SampleTime) ||
		snapshot.KubeletStartTime.After(snapshot.SampleTime) || snapshot.PodCgroupStartTime.After(snapshot.SampleTime) ||
		snapshot.SampleTime.IsZero() || snapshot.SampleTime.Unix() == 0 ||
		snapshot.SampleTime.After(now.Add(kubeletSampleFutureSkewTolerance)) ||
		snapshot.AvailableBytes < 0 || snapshot.CapacityBytes <= 0 || snapshot.AvailableBytes > snapshot.CapacityBytes {
		return nil, fmt.Errorf("invalid kubelet Pod-domain sample: available=%d capacity=%d nodeCapacity=%d sampleTime=%s",
			snapshot.AvailableBytes, snapshot.CapacityBytes, snapshot.NodeCapacityBytes, snapshot.SampleTime)
	}
	age := now.Sub(snapshot.SampleTime)
	if age < 0 {
		age = 0
	}
	if age > maxAge {
		return nil, fmt.Errorf("%w: age=%s maxAge=%s sampleTime=%s", errKubeletMemoryStale, age, maxAge, snapshot.SampleTime)
	}
	if targetReserve != nil || override == nil {
		if s.kubeletConfigError != nil {
			return nil, s.kubeletConfigError
		}
		if s.kubeletConfig == nil {
			return nil, errKubeletMemoryConfig
		}
	}
	kubeletReserve := int64(-1)
	if targetReserve != nil {
		var err error
		kubeletReserve, err = kubeletSystemReservedMemory(snapshot, s.kubeletConfig)
		if err != nil {
			return nil, err
		}
	}
	reserve, reserveSource := kubeletReserve, kubeletMemorySourceKubelet
	capacity, available := snapshot.CapacityBytes, snapshot.AvailableBytes
	if targetReserve != nil {
		if kubeletReserve < 0 {
			return nil, fmt.Errorf("%w: system reservation", errKubeletMemoryConfig)
		}
		reserve, reserveSource = *targetReserve, kubeletMemorySourceCustom
		if kubeletReserve > math.MaxInt64-snapshot.CapacityBytes || reserve >= snapshot.CapacityBytes+kubeletReserve {
			return nil, fmt.Errorf("target system reservation leaves no valid Pod-domain capacity")
		}
		// The override is a byte budget, not a cgroup limit: do not page-align it.
		capacity += kubeletReserve - reserve
		// Negative target available means usage exceeds the target budget.
		available += kubeletReserve - reserve
	}
	thresholdSource := kubeletMemorySourceKubelet
	var thresholdValue evictionapi.ThresholdValue
	if override != nil {
		thresholdValue, thresholdSource = *override, kubeletMemorySourceCustom
	} else {
		raw, ok := s.kubeletConfig.EvictionHard["memory.available"]
		if !ok {
			return nil, fmt.Errorf("%w: hard threshold", errKubeletMemoryConfig)
		}
		value, ignored, err := evictionconfig.ParseKubeletMemoryHardThreshold(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: hard threshold: %v", errKubeletMemoryConfig, err)
		}
		if ignored {
			return nil, nil
		}
		thresholdValue = value
	}
	threshold := evictionapi.GetThresholdQuantity(thresholdValue, resource.NewQuantity(capacity, resource.BinarySI)).Value()
	if threshold < 0 || threshold >= capacity {
		return nil, fmt.Errorf("memory hard threshold outside target Pod-domain capacity")
	}
	return &kubeletMemoryObservation{
		NodeStartTime: snapshot.NodeStartTime, KubeletStartTime: snapshot.KubeletStartTime,
		PodCgroupStartTime: snapshot.PodCgroupStartTime, SampleTime: snapshot.SampleTime,
		Available: available, Capacity: capacity, Reserve: reserve, Threshold: threshold,
		KubeletReserve: kubeletReserve, ReserveSource: reserveSource, ThresholdSource: thresholdSource,
	}, nil
}

// Validate the raw decision without replacing it, advancing its generation,
// or emitting another sample. Called under the plugin lock by decision consumers.
func (s *SystemPressureEvictionPlugin) kubeletMemoryDecisionIsFresh(conf *dynamic.Configuration, now time.Time, forecast *pressureForecast) bool {
	if s.kubeletDecision == nil {
		return false
	}
	current, err := s.kubeletMemoryObservation(conf, now)
	if err != nil || current == nil {
		return false
	}
	// Compensation belongs to an exact sample; raw pressure can survive a
	// refresh in the same budget and identity. Check both against this read.
	if forecast.hit && !s.kubeletForecastMatches(current) {
		*forecast = pressureForecast{}
	}
	previous := *s.kubeletDecision
	if current.SampleTime.Before(previous.SampleTime) ||
		(current.Available < current.Threshold) != (previous.Available < previous.Threshold) {
		return false
	}
	// Normal refreshes retain pressure in the same budget and identity.
	previous.SampleTime, previous.Available = current.SampleTime, current.Available
	if current.ReserveSource == kubeletMemorySourceKubelet {
		// Following uses the actual Pod budget, not verified reserve metadata.
		previous.Reserve, previous.KubeletReserve = current.Reserve, current.KubeletReserve
	}
	return previous == *current
}

func (s *SystemPressureEvictionPlugin) detectKubeletMemoryPressure(conf *dynamic.Configuration) (systemPressureResult, error) {
	// Fetch the snapshot once and capture now afterwards so a concurrent update
	// cannot produce a mismatched snapshot or a false future-timestamp error.
	snapshot, _ := s.metaServer.MetricsFetcher.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey).(*kubeletmetric.MemoryPressureSnapshot)
	now := time.Now()
	if snapshot != nil {
		s.currentSourceDetail.raw = fmt.Sprintf("snapshot_available=%d snapshot_capacity=%d node_capacity=%d",
			snapshot.AvailableBytes, snapshot.CapacityBytes, snapshot.NodeCapacityBytes)
		if !snapshot.SampleTime.IsZero() && !snapshot.SampleTime.After(now.Add(kubeletSampleFutureSkewTolerance)) {
			age := now.Sub(snapshot.SampleTime)
			if age < 0 {
				age = 0
			}
			s.currentSourceDetail.sampleTime = snapshot.SampleTime
			_ = s.emitter.StoreFloat64(metricsNameSystemKubeletMemorySampleAge, age.Seconds(), metrics.MetricTypeNameRaw)
		}
	}
	obs, err := s.kubeletMemoryObservationFromSnapshot(snapshot, conf, now)
	var configError int64
	if errors.Is(err, errKubeletMemoryConfig) {
		configError = 1
		general.Warningf("kubelet memory configuration unavailable: %v", err)
	}
	_ = s.emitter.StoreInt64(metricsNameKubeletMemoryConfigError, configError, metrics.MetricTypeNameRaw)
	s.kubeletDecision = obs
	state := kubeletMemoryStateValid
	if err != nil {
		state = kubeletMemoryStateUnavailable
	} else if obs == nil {
		state = kubeletMemoryStateDisabled
	}
	for _, candidate := range []string{kubeletMemoryStateValid, kubeletMemoryStateUnavailable, kubeletMemoryStateDisabled} {
		var value int64
		if state == candidate {
			value = 1
		}
		_ = s.emitter.StoreInt64(metricsNameSystemKubeletMemoryState, value, metrics.MetricTypeNameRaw, metrics.MetricTag{Key: metricsTagKeyState, Val: candidate})
	}
	if err != nil || obs == nil {
		return systemPressureResult{}, err
	}
	for _, v := range []struct {
		name  string
		value int64
	}{
		{metricsTagValueKubeletAvailableBytes, obs.Available},
		{metricsTagValueKubeletCapacityBytes, obs.Capacity},
		{metricsTagValueKubeletEffectiveReserveBytes, obs.Reserve},
		{metricsTagValueKubeletEffectiveThresholdBytes, obs.Threshold},
		{metricsTagValueKubeletAvailableMinusThresholdBytes, obs.Available - obs.Threshold},
	} {
		if v.name == metricsTagValueKubeletEffectiveReserveBytes && v.value < 0 {
			continue
		}
		_ = s.emitter.StoreInt64(metricsNameSystemKubeletMemoryRaw, v.value, metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: metricsTagKeyMetricName, Val: v.name}, metrics.MetricTag{Key: metricsTagKeyReserveSource, Val: obs.ReserveSource},
			metrics.MetricTag{Key: metricsTagKeyThresholdSource, Val: obs.ThresholdSource})
	}
	var nodeCapacity int64
	if snapshot != nil {
		nodeCapacity = snapshot.NodeCapacityBytes
	}
	s.currentSourceDetail = systemPressureSourceDetail{
		raw:        fmt.Sprintf("available=%d capacity=%d reserve=%d node_capacity=%d", obs.Available, obs.Capacity, obs.Reserve, nodeCapacity),
		threshold:  fmt.Sprintf("hard=%d reserve_source=%s threshold_source=%s", obs.Threshold, obs.ReserveSource, obs.ThresholdSource),
		sampleTime: obs.SampleTime,
	}
	general.Infof("kubelet Pod-domain memory reserveSource=%s thresholdSource=%s available=%d capacity=%d reserve=%d threshold=%d sampleTime=%s", obs.ReserveSource, obs.ThresholdSource, obs.Available, obs.Capacity, obs.Reserve, obs.Threshold, obs.SampleTime)
	hit := obs.Available < obs.Threshold
	return systemPressureResult{fullEviction: hit, reclaimedEviction: hit}, nil
}
