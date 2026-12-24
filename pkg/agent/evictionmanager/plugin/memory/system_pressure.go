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

package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/kcc"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/process"
)

const (
	EvictionPluginNameSystemMemoryPressure = "system-memory-pressure-eviction-plugin"
	EvictionScopeSystemMemory              = "SystemMemory"
	evictionConditionMemoryPressure        = "MemoryPressure"
	syncTolerationTurns                    = 3
	minMemPressure                         = 1
	minPods                                = 3
	metricsNameSystemPressureSample        = "system_pressure_sample_count"
	metricsNameSystemPressureSampleError   = "system_pressure_sample_error_count"
	metricsNameSystemPressurePolicyBranch  = "system_pressure_policy_branch_count"
	metricsTagKeyBranch                    = "branch"
	metricsTagKeySource                    = "source"
	metricsTagKeySignal                    = "signal"
	metricsTagKeyErrorClass                = "error_class"
	metricsTagValueSignalFullEviction      = "full_eviction"
	metricsTagValueSignalReclaimedEviction = "reclaimed_eviction"
	metricsTagValueSignalError             = "error"
	metricsTagValueSignalStale             = "stale"
	metricsTagValueErrorClassInvalid       = "invalid"
	metricsTagValueErrorClassStale         = "stale"
	metricsTagValueErrorClassConfig        = "config"
)

func NewSystemPressureEvictionPlugin(_ *client.GenericClientSet, _ events.EventRecorder,
	metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter, conf *config.Configuration,
) plugin.EvictionPlugin {
	p := &SystemPressureEvictionPlugin{
		StopControl: process.NewStopControl(time.Time{}),
		systemPressureEnv: systemPressureEnv{
			pluginName:                EvictionPluginNameSystemMemoryPressure,
			emitter:                   emitter,
			metaServer:                metaServer,
			zoneInfoFile:              consts.ProcZoneInfoPath,
			useWholePodRanking:        conf.SystemPressureUseWholePodRanking,
			supportedQosLevels:        sets.NewString(apiconsts.PodAnnotationQoSLevelDedicatedCores, apiconsts.PodAnnotationQoSLevelSharedCores),
			evictionManagerSyncPeriod: conf.EvictionManagerSyncPeriod,
			coolDownPeriod:            conf.SystemPressureCoolDownPeriod,
			syncPeriod:                time.Duration(conf.SystemPressureSyncPeriod) * time.Second,
			kubeletMemorySampleMaxAge: conf.KubeletMemorySampleMaxAge,
			trendConfig:               conf.SystemPressureTrend,
			hostPSIConfig:             conf.HostMemoryPSI,
			workloadPSIConfig:         normalizeWorkloadMemoryPSIConfig(conf.WorkloadMemoryPSI),
			dynamicConfig:             conf.DynamicAgentConfiguration,
			qosConf:                   conf.QoSConfiguration,
			reclaimedPodFilter:        conf.CheckReclaimedQoSForPod,
			evictionHelper:            NewEvictionHelper(emitter, metaServer, conf),
			workloadPaths:             append([]string(nil), conf.WorkloadPaths...),
			memSomeThreshold:          conf.MemPressureSomeThreshold,
			memFullThreshold:          conf.MemPressureFullThreshold,
			memPressureDuration:       conf.MemPressureDuration,
			readSystemWatermark:       readSystemWatermark,
			readKswapdSteal:           readSystemKswapdSteal,
			readWorkloadHostMemory:    readSystemWorkloadHostMemory,
			readWorkloadRoot:          readWorkloadRootSnapshot,
			readWorkloadLeaf:          readWorkloadLeafSnapshot,
			readWorkloadLeafUsage:     readCgroupMemoryUsage,
			statCgroup:                os.Stat,
			nowFunc:                   time.Now,
		},
		detectors: systemPressureDetectors(),
	}
	if manager, ok := metaServer.ConfigurationManager.(interface {
		AddConfigHook(...kcc.ConfigurationHook)
	}); ok {
		manager.AddConfigHook(func(_ context.Context, old, next *dynamic.Configuration) error {
			if systemDetectionConfigChanged(old, next) {
				p.Lock()
				defer p.Unlock()
				p.invalidateSystemDetection(old, next)
			}
			return nil
		})
	}
	return p
}

// systemPressureEnv holds immutable dependencies, static configuration, and
// reader hooks shared between the plugin and its per-round sampling worker.
type systemPressureEnv struct {
	emitter                   metrics.MetricEmitter
	reclaimedPodFilter        func(pod *v1.Pod) (bool, error)
	evictionManagerSyncPeriod time.Duration
	pluginName                string
	metaServer                *metaserver.MetaServer
	zoneInfoFile              string
	useWholePodRanking        bool
	evictionHelper            *EvictionHelper
	supportedQosLevels        sets.String

	syncPeriod                time.Duration
	kubeletMemorySampleMaxAge time.Duration
	coolDownPeriod            int
	dynamicConfig             *dynamic.DynamicAgentConfiguration
	qosConf                   *generic.QoSConfiguration
	trendConfig               staticconfig.SystemPressureTrendConfiguration
	hostPSIConfig             staticconfig.HostMemoryPSIConfiguration
	workloadPSIConfig         staticconfig.WorkloadMemoryPSIConfiguration

	workloadPaths       []string
	memSomeThreshold    int
	memFullThreshold    int
	memPressureDuration int

	readSystemWatermark    func() (systemWatermarkSample, error)
	readKswapdSteal        func() (uint64, time.Time, error)
	readHostMemoryStall    func() hostMemoryStallSample
	readWorkloadHostMemory func() (workloadHostMemorySample, error)
	readWorkloadRoot       func(string) (cgroupMemorySnapshot, error)
	readWorkloadLeaf       func(string) (cgroupPSISample, cgroupMemoryEventsLocal, error)
	readWorkloadLeafUsage  func(string) (cgroupMemoryUsage, error)
	statCgroup             func(string) (os.FileInfo, error)
	nowFunc                func() time.Time
}

// systemPressureSampleState owns every mutable per-detector sampling state so
// newSamplingWorker and disabled-mode resets cannot forget individual fields.
type systemPressureSampleState struct {
	kswapdStealPreviousCycle       uint64
	kswapdStealPreviousCycleTime   time.Time
	kswapdStealRateExceedStartTime *time.Time
	kubeletTrend, watermarkTrend   pressureTrend
	hostMemoryPSI                  hostMemoryPSIHistory
	kubeletDecision                *kubeletMemoryObservation
	kubeletConfig                  *native.KubeletConfiguration
	kubeletConfigError             error
	watermarkSampleTime            time.Time

	// PSI state is scoped to the actual cgroup root, not the object source.
	workloadPSIStates    map[string]workloadPSIState
	workloadPSIBaselines map[string]workloadPSIRootBaseline
	workloadHostBaseline *workloadHostMemorySample
	currentSourceDetail  systemPressureSourceDetail
}

func (st systemPressureSampleState) clone() systemPressureSampleState {
	out := st
	out.currentSourceDetail = systemPressureSourceDetail{}
	if st.kswapdStealRateExceedStartTime != nil {
		t := *st.kswapdStealRateExceedStartTime
		out.kswapdStealRateExceedStartTime = &t
	}
	if st.workloadHostBaseline != nil {
		b := *st.workloadHostBaseline
		out.workloadHostBaseline = &b
	}
	if st.workloadPSIStates != nil {
		out.workloadPSIStates = make(map[string]workloadPSIState, len(st.workloadPSIStates))
		for root, state := range st.workloadPSIStates {
			out.workloadPSIStates[root] = state
		}
	}
	if st.workloadPSIBaselines != nil {
		out.workloadPSIBaselines = make(map[string]workloadPSIRootBaseline, len(st.workloadPSIBaselines))
		for root, base := range st.workloadPSIBaselines {
			out.workloadPSIBaselines[root] = base.clone()
		}
	}
	return out
}

func (st *systemPressureSampleState) reset() {
	*st = systemPressureSampleState{}
}

// SystemPressureEvictionPlugin implements the EvictPlugin interface.
// It evaluates host-wide system memory pressure through two independent boolean
// policy expressions: full eviction (evictionTriggered) and reclaimed-only
// eviction (reclaimedEvictionTriggered). Full eviction takes precedence over
// reclaimed eviction during victim selection, while both share the same TopN,
// cooldown, and host-wide candidate domain.
type SystemPressureEvictionPlugin struct {
	*process.StopControl
	sync.Mutex
	// Only the sampler owns continuous detector state; readers never wait on I/O.
	samplingLock sync.Mutex

	systemPressureEnv
	systemPressureSampleState

	// The two decisions may coexist. Full eviction broadens the candidate
	// scope at consumption time; it does not erase reclaimed pressure.
	evictionTriggered          bool
	reclaimedEvictionTriggered bool
	lastEvictionTime           time.Time
	detectionConfig            *dynamic.Configuration
	detectionTime              time.Time
	// A trend-only update can discard forecast work without dropping raw results.
	detectionConfigGeneration uint64
	trendConfigGeneration     uint64
	detectionGeneration       uint64
	evictionPolicy            systemPressurePolicy
	reclaimedPolicy           systemPressurePolicy
	detectors                 []systemPressureDetector
}

func (s *SystemPressureEvictionPlugin) Name() string {
	if s == nil {
		return ""
	}

	return s.pluginName
}

func (s *SystemPressureEvictionPlugin) Start() {
	general.RegisterHeartbeatCheck(EvictionPluginNameSystemMemoryPressure, syncTolerationTurns*s.syncPeriod,
		general.HealthzCheckStateNotReady, syncTolerationTurns*s.syncPeriod)
	go wait.UntilWithContext(context.TODO(), s.detectSystemPressures, s.syncPeriod)
}

// ThresholdMet returns HARD_MET when system-level eviction is enabled, the last
// detection round is fresh, and either full or reclaimed policy matched. It
// attaches a node-level MemoryPressure taint condition whenever
// reclaimedEvictionTriggered is true or observedFullMet() matches (excluding
// evictionOnly sources such as host-memory-psi and forecast-only hits).
func (s *SystemPressureEvictionPlugin) ThresholdMet(_ context.Context, _ *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	resp := &pluginapi.ThresholdMetResponse{
		MetType: pluginapi.ThresholdMetType_NOT_MET,
	}

	// TODO maybe we should set timeout for this lock operation in case it blocks the entire sync loop
	s.Lock()
	defer s.Unlock()

	dynamicConfig := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(dynamicConfig)
	if !dynamicConfig.EnableSystemLevelEviction {
		return resp, nil
	}

	fresh := s.detectionIsFresh()
	if fresh && (s.evictionTriggered || s.reclaimedEvictionTriggered) {
		resp = &pluginapi.ThresholdMetResponse{
			MetType:       pluginapi.ThresholdMetType_HARD_MET,
			EvictionScope: EvictionScopeSystemMemory,
			Condition: &pluginapi.Condition{
				ConditionType: pluginapi.ConditionType_NODE_CONDITION,
				Effects:       []string{string(v1.TaintEffectNoSchedule)},
				ConditionName: evictionConditionMemoryPressure,
				MetCondition:  true,
			},
		}
		if !s.reclaimedEvictionTriggered && !s.observedFullMet() {
			resp.Condition = nil
		}
	}

	ageMs := float64(-1)
	if !s.detectionTime.IsZero() {
		ageMs = float64(time.Since(s.detectionTime)) / float64(time.Millisecond)
	}
	general.Infof("ThresholdMet result, generation=%d fresh=%v detectionAgeMs=%.1f evictionTriggered=%v reclaimedEvictionTriggered=%v observedFull=%v fullReasons=%v reclaimedReasons=%v",
		s.detectionGeneration, fresh, ageMs, s.evictionTriggered, s.reclaimedEvictionTriggered,
		s.observedFullMet(), s.evictionPolicy.matchingBranchTags(s.fullSignalMet),
		s.reclaimedPolicy.matchingBranchTags(s.reclaimedSignalMet))

	return resp, nil
}

func (s *SystemPressureEvictionPlugin) detectSystemPressures(ctx context.Context) {
	s.samplingLock.Lock()
	defer s.samplingLock.Unlock()
	s.Lock()
	conf := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(conf)
	if !conf.EnableSystemLevelEviction {
		// Disabled rounds still revoke old results and clean source-owned gauges,
		// but do not prepare inputs or copy the sampling worker's state.
		for i := range s.detectors {
			s.detectors[i].result, s.detectors[i].sampled = systemPressureResult{}, false
			s.detectors[i].forecast = pressureForecast{}
			s.detectors[i].detail = systemPressureSourceDetail{}
		}
		s.evictionTriggered, s.reclaimedEvictionTriggered = false, false
		s.detectionTime = time.Time{}
		s.systemPressureSampleState.reset()
		s.detectionGeneration++
		detectors := append([]systemPressureDetector(nil), s.detectors...)
		s.Unlock()
		for _, detector := range detectors {
			if detector.inactive != nil {
				detector.inactive(s)
			}
		}
		_ = general.UpdateHealthzState(EvictionPluginNameSystemMemoryPressure, general.HealthzCheckStateReady, "")
		return
	}
	generation, trendGeneration := s.detectionConfigGeneration, s.trendConfigGeneration
	detectors := append([]systemPressureDetector(nil), s.detectors...)
	sources := systemPressureSources(s.evictionPolicy.expr, s.reclaimedPolicy.expr)
	s.Unlock()
	// Source-specific preparation runs outside the result lock. Its result is
	// applied only to the worker after the generic configuration fence passes.
	prepared := make([]func(*SystemPressureEvictionPlugin), len(detectors))
	for i := range detectors {
		detector := &detectors[i]
		if !sources.Has(detector.source) {
			if detector.inactive != nil {
				detector.inactive(s)
			}
			continue
		}
		if detector.prepare != nil {
			prepared[i] = detector.prepare(ctx, s, conf)
		}
	}
	s.Lock()
	current := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(current)
	if generation != s.detectionConfigGeneration || systemRawDetectionConfigChanged(conf, current) {
		s.Unlock()
		return
	}
	worker := s.newSamplingWorker()
	for _, apply := range prepared {
		if apply != nil {
			apply(worker)
		}
	}
	// An unfinished round cannot combine old source results with new ones.
	for i := range s.detectors {
		s.detectors[i].result, s.detectors[i].sampled = systemPressureResult{}, false
		s.detectors[i].forecast = pressureForecast{}
		s.detectors[i].detail = systemPressureSourceDetail{}
	}
	s.evictionTriggered, s.reclaimedEvictionTriggered = false, false
	s.detectionTime = time.Time{}
	s.detectionGeneration++
	s.Unlock()
	var errs []error
	for i := range worker.detectors {
		detector := &worker.detectors[i]
		if !sources.Has(detector.source) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		startedAt := time.Now()
		// Each source gets one detection interval as a cooperative budget.
		// Context-aware work can stop so independent samples refresh next round.
		sampleCtx, cancel := context.WithTimeout(ctx, s.syncPeriod)
		result, sourceErr := detector.collect(sampleCtx, worker, conf)
		cancel()
		detector.sampledAt = startedAt
		if !s.publishPressureSample(worker, i, conf, generation, trendGeneration, ctx) {
			return
		}
		s.emitSystemPressureSample(detector.source, result, sourceErr)
		errs = append(errs, sourceErr)
		general.Infof("system pressure source=%s fullEviction=%v reclaimedEviction=%v error=%v",
			detector.source, result.fullEviction, result.reclaimedEviction, sourceErr)
	}
	_ = general.UpdateHealthzStateByError(EvictionPluginNameSystemMemoryPressure, utilerrors.NewAggregate(errs))
	s.Lock()
	defer s.Unlock()
	current = s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(current)
	if s.detectionConfigGeneration != generation || systemRawDetectionConfigChanged(conf, current) {
		return
	}
	now := time.Now()
	s.emitSystemPressurePolicyBranches()
	s.emitSystemPressureForecasts(now)
	general.Infof("%s", s.formatSystemPressureDecision(now))
	for _, action := range []struct {
		hit  bool
		name string
	}{
		{s.reclaimedEvictionTriggered, metricsTagValueActionReclaimedEviction},
		{s.evictionTriggered, metricsTagValueActionEviction},
	} {
		if action.hit {
			_ = s.emitter.StoreInt64(metricsNameThresholdMet, 1, metrics.MetricTypeNameCount,
				metrics.ConvertMapToTags(map[string]string{
					metricsTagKeyEvictionScope:  EvictionScopeSystemMemory,
					metricsTagKeyDetectionLevel: metricsTagValueDetectionLevelSystem,
					metricsTagKeyAction:         action.name,
				})...)
		}
	}
}

// newSamplingWorker is called under the result lock. It owns every mutable
// detector timer, but shares immutable dependencies and read functions.
func (s *SystemPressureEvictionPlugin) newSamplingWorker() *SystemPressureEvictionPlugin {
	return &SystemPressureEvictionPlugin{
		systemPressureEnv:         s.systemPressureEnv,
		evictionPolicy:            s.evictionPolicy,
		systemPressureSampleState: s.systemPressureSampleState.clone(),
		detectors:                 append([]systemPressureDetector(nil), s.detectors...),
	}
}

func (s *SystemPressureEvictionPlugin) publishPressureSample(worker *SystemPressureEvictionPlugin, i int,
	conf *dynamic.Configuration, generation, trendGeneration uint64, ctx context.Context,
) bool {
	s.Lock()
	defer s.Unlock()
	current := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(current)
	if ctx.Err() != nil || generation != s.detectionConfigGeneration || systemRawDetectionConfigChanged(conf, current) {
		return false
	}
	detector := worker.detectors[i]
	if detector.publishTrend != nil {
		if trendGeneration == s.trendConfigGeneration {
			detector.publishTrend(s, worker)
		} else {
			// Keep the raw result, but do not restore trend work from before a switch change.
			detector.forecast = pressureForecast{}
		}
	}
	s.detectors[i] = detector
	if detector.publish != nil {
		detector.publish(s, worker)
	}
	s.detectionTime = s.detectors[i].sampledAt
	s.evaluateSystemPressurePolicies()
	s.detectionGeneration++
	return true
}

// Count sampled pressure hits and errors; these are not executed Pod evictions.
func (s *SystemPressureEvictionPlugin) emitSystemPressureSample(source string, result systemPressureResult, sourceErr error) {
	stale := errors.Is(sourceErr, errKubeletMemoryStale)
	for _, signal := range [...]struct {
		name string
		hit  bool
	}{
		{metricsTagValueSignalFullEviction, result.fullEviction},
		{metricsTagValueSignalReclaimedEviction, result.reclaimedEviction},
		{metricsTagValueSignalError, sourceErr != nil && !stale},
		{metricsTagValueSignalStale, stale},
	} {
		if signal.name == metricsTagValueSignalStale && source != evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory {
			continue
		}
		var value int64
		if signal.hit {
			value = 1
		}
		// Preserve the existing source/signal series. Classification is a
		// separate counter, so existing dashboards do not change cardinality.
		_ = s.emitter.StoreInt64(metricsNameSystemPressureSample, value, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: metricsTagKeySource, Val: source}, metrics.MetricTag{Key: metricsTagKeySignal, Val: signal.name})
	}
	if sourceErr != nil {
		class := metricsTagValueErrorClassInvalid
		if stale {
			class = metricsTagValueErrorClassStale
		} else if errors.Is(sourceErr, errKubeletMemoryConfig) {
			class = metricsTagValueErrorClassConfig
		}
		_ = s.emitter.StoreInt64(metricsNameSystemPressureSampleError, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: metricsTagKeySource, Val: source}, metrics.MetricTag{Key: metricsTagKeyErrorClass, Val: class})
	}
}

func (s *SystemPressureEvictionPlugin) detectSystemKswapdStealPressure(conf *dynamic.Configuration) (systemPressureResult, error) {
	if conf.SystemKswapdRateThreshold < 0 || conf.SystemKswapdRateExceedDurationThreshold < 0 {
		s.resetKswapdPressure()
		return systemPressureResult{}, fmt.Errorf("system kswapd thresholds must be non-negative")
	}
	counter, sampledAt, err := s.readKswapdSteal()
	if err != nil {
		s.resetKswapdPressure()
		return systemPressureResult{}, err
	}
	maxGap := time.Duration(syncTolerationTurns) * s.syncPeriod
	now := time.Now()
	if sampledAt.IsZero() || sampledAt.Unix() == 0 || sampledAt.After(now) || now.Sub(sampledAt) > maxGap {
		s.resetKswapdPressure()
		return systemPressureResult{}, fmt.Errorf("invalid or stale system kswapd sample")
	}
	previous, previousTime := s.kswapdStealPreviousCycle, s.kswapdStealPreviousCycleTime
	if sampledAt.Equal(previousTime) {
		if counter != previous {
			s.resetKswapdPressure()
			return systemPressureResult{}, fmt.Errorf("system kswapd counter changed without advancing sample time")
		}
		// A repeated sample cannot provide a current-cycle pressure decision.
		return systemPressureResult{}, nil
	}
	s.kswapdStealPreviousCycle, s.kswapdStealPreviousCycleTime = counter, sampledAt
	if previousTime.IsZero() || sampledAt.Before(previousTime) ||
		sampledAt.Sub(previousTime) > maxGap || counter < previous {
		s.kswapdStealRateExceedStartTime = nil
		return systemPressureResult{}, nil
	}
	diff := counter - previous
	rate := float64(diff) / sampledAt.Sub(previousTime).Seconds()
	if math.IsInf(rate, 0) || math.IsNaN(rate) {
		s.resetKswapdPressure()
		return systemPressureResult{}, fmt.Errorf("invalid system kswapd rate")
	}
	_ = s.emitter.StoreFloat64(metricsNameSystemMetric, float64(diff), metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: metricsTagKeyMetricName, Val: metricsTagValueSystemKswapdDiff})
	s.currentSourceDetail = systemPressureSourceDetail{
		raw:        fmt.Sprintf("rate=%.1f diff=%d duration_s=0", rate, diff),
		threshold:  fmt.Sprintf("rate=%d duration_s=%d", conf.SystemKswapdRateThreshold, conf.SystemKswapdRateExceedDurationThreshold),
		sampleTime: sampledAt,
	}
	if rate < float64(conf.SystemKswapdRateThreshold) {
		s.kswapdStealRateExceedStartTime = nil
		return systemPressureResult{}, nil
	}
	if s.kswapdStealRateExceedStartTime == nil {
		s.kswapdStealRateExceedStartTime = &previousTime
	}
	duration := sampledAt.Sub(*s.kswapdStealRateExceedStartTime).Seconds()
	s.currentSourceDetail.raw = fmt.Sprintf("rate=%.1f diff=%d duration_s=%.1f", rate, diff, duration)
	_ = s.emitter.StoreFloat64(metricsNameSystemMetric, duration, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: metricsTagKeyMetricName, Val: metricsTagValueSystemKswapdRateExceedDuration})
	general.Infof("system kswapd pressure rate=%.1f duration=%.1f threshold=%d durationThreshold=%d",
		rate, duration, conf.SystemKswapdRateThreshold, conf.SystemKswapdRateExceedDurationThreshold)
	hit := duration >= float64(conf.SystemKswapdRateExceedDurationThreshold)
	return systemPressureResult{fullEviction: hit, reclaimedEviction: hit}, nil
}

func (s *SystemPressureEvictionPlugin) resetKswapdPressure() {
	s.kswapdStealPreviousCycle = 0
	s.kswapdStealPreviousCycleTime = time.Time{}
	s.kswapdStealRateExceedStartTime = nil
}

// Published configurations are immutable. Compare only the detector inputs so
// unrelated AQC changes do not restart continuous-pressure timers.
func (s *SystemPressureEvictionPlugin) refreshDetectionConfig(conf *dynamic.Configuration) {
	s.evictionPolicy.refresh("system eviction", conf.SystemEvictionPolicy,
		evictionconfig.DefaultSystemEvictionPolicy, evictionconfig.ParseSystemEvictionPolicy)
	s.reclaimedPolicy.refresh("system reclaimed eviction", conf.SystemReclaimedEvictionPolicy,
		evictionconfig.DefaultSystemReclaimedEvictionPolicy, evictionconfig.ParseSystemReclaimedEvictionPolicy)
	old := s.detectionConfig
	if old == conf {
		return
	}
	if systemDetectionConfigChanged(old, conf) {
		s.invalidateSystemDetection(old, conf)
	}
	s.detectionConfig = conf
}

func (s *SystemPressureEvictionPlugin) invalidateSystemDetection(old, next *dynamic.Configuration) {
	if !systemRawDetectionConfigChanged(old, next) && systemDetectionConfigChanged(old, next) {
		// Switch-only updates invalidate forecast work, not already published
		// raw pressure or the existing reclaimed-pressure timers.
		for i := range s.detectors {
			d := &s.detectors[i]
			switch d.source {
			case evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory:
				if old.EnableSystemKubeletMemoryTrend == next.EnableSystemKubeletMemoryTrend {
					continue
				}
				s.kubeletTrend = pressureTrend{}
			case evictionconfig.SystemEvictionTriggerSystemWatermark:
				if old.EnableSystemWatermarkTrend == next.EnableSystemWatermarkTrend {
					continue
				}
				s.watermarkTrend = pressureTrend{}
			default:
				continue
			}
			d.forecast = pressureForecast{}
		}
		s.trendConfigGeneration++
		s.evaluateSystemPressurePolicies()
		s.detectionGeneration++
		return
	}
	oldSources, nextSources := systemDetectionSources(old), systemDetectionSources(next)
	if old == nil || !reflect.DeepEqual(old.SystemEvictionPolicy, next.SystemEvictionPolicy) || old.EnableSystemKubeletMemoryTrend != next.EnableSystemKubeletMemoryTrend {
		s.kubeletTrend = pressureTrend{}
	}
	if old == nil || !reflect.DeepEqual(old.SystemEvictionPolicy, next.SystemEvictionPolicy) || old.EnableSystemWatermarkTrend != next.EnableSystemWatermarkTrend {
		s.watermarkTrend = pressureTrend{}
	}
	for i := range s.detectors {
		s.detectors[i].invalidate(s, old, next, oldSources, nextSources)
	}
	s.evictionTriggered = false
	s.reclaimedEvictionTriggered = false
	s.detectionTime = time.Time{}
	s.detectionConfigGeneration++
	s.detectionGeneration++
}

// evictionAction converts independent pressure decisions to the existing
// candidate scope. One selection shares TopN, cooldown and deletion options.
func (s *SystemPressureEvictionPlugin) evictionAction() int {
	if s.evictionTriggered {
		return actionEviction
	}
	if s.reclaimedEvictionTriggered {
		return actionReclaimedEviction
	}
	return actionNoop
}

func (s *SystemPressureEvictionPlugin) detectionIsFresh() bool {
	conf, now := s.dynamicConfig.GetDynamicConfiguration(), time.Now()
	changed := false
	for i := range s.detectors {
		if s.detectors[i].revalidate(s, conf, now) {
			changed = true
		}
	}
	if changed {
		s.evaluateSystemPressurePolicies()
		s.detectionGeneration++
		if !(s.evictionTriggered || s.reclaimedEvictionTriggered) {
			return false
		}
	}
	age := now.Sub(s.detectionTime)
	return !s.detectionTime.IsZero() && age >= 0 && age <= time.Duration(syncTolerationTurns)*s.syncPeriod
}

func wholePodMappingInvalid(initial, current metrictypes.PodMetricTarget, handled bool, err error) bool {
	if initial.Pod != nil && !handled {
		return true
	}
	return handled && (err != nil || !initial.SameMapping(current) || current.Pod == nil || current.CgroupPath == "" ||
		current.Pod.DeletionTimestamp != nil || current.Pod.Status.Phase == v1.PodFailed || current.Pod.Status.Phase == v1.PodSucceeded)
}

func evictionGracePeriod(dynamicConfig *dynamic.Configuration, action int) int64 {
	switch action {
	case actionReclaimedEviction:
		return dynamicConfig.MemoryPressureEvictionConfiguration.ReclaimedGracePeriod
	case actionEviction:
		return dynamicConfig.MemoryPressureEvictionConfiguration.GracePeriod
	default:
		return evictionconfig.DefaultGracePeriod
	}
}

func (s *SystemPressureEvictionPlugin) selectTargetNumaID() int {
	targetNumaID := nonExistNumaID
	var minFree uint64 = ^uint64(0)
	zoneinfo := machine.GetNormalZoneInfo(s.zoneInfoFile)
	for _, numaID := range s.metaServer.CPUDetails.NUMANodes().ToSliceNoSortInt() {
		if numaID < len(zoneinfo) && zoneinfo[numaID].Node == int64(numaID) {
			if free := zoneinfo[numaID].Free; free < minFree {
				minFree, targetNumaID = free, numaID
			}
		}
	}
	return targetNumaID
}

func (s *SystemPressureEvictionPlugin) filterEvictionCandidates(ctx context.Context, activePods []*v1.Pod,
	dynamicConfig *dynamic.Configuration,
) ([]*v1.Pod, int, map[string]metrictypes.PodMetricTarget, mappingErrorSummary, error) {
	targetNumaID := nonExistNumaID
	candidates := activePods
	mappingTargets := make(map[string]metrictypes.PodMetricTarget)
	var mappingErrors mappingErrorSummary

	if !s.useWholePodRanking {
		targetNumaID = s.selectTargetNumaID()
		if targetNumaID != nonExistNumaID {
			candidates = s.evictionHelper.getCandidates(activePods, targetNumaID, dynamicConfig.NumaVictimMinimumUtilizationThreshold)
		}
		return candidates, targetNumaID, mappingTargets, mappingErrors, nil
	}

	// An unavailable whole-Pod mapping must not become a preferred victim
	// through the historical missing-metric comparator. Ordinary Pods and
	// valid mappings with resource-sampling failures keep that behavior.
	filtered := make([]*v1.Pod, 0, len(candidates))
	for _, p := range candidates {
		if ctx != nil && ctx.Err() != nil {
			return nil, targetNumaID, nil, mappingErrors, ctx.Err()
		}
		target, handled, err := s.metaServer.ResolvePodMetricTarget(ctx, p)
		if handled {
			if err != nil || target.Pod == nil || target.CgroupPath == "" {
				if err == nil {
					err = fmt.Errorf("whole-Pod mapping is incomplete")
				}
				mappingErrors.add(string(p.UID), err)
				continue
			}
			mappingTargets[string(p.UID)] = target
		}
		filtered = append(filtered, p)
	}
	return filtered, targetNumaID, mappingTargets, mappingErrors, nil
}

func (s *SystemPressureEvictionPlugin) recheckEvictionTargets(ctx context.Context, podToEvictMap map[string]*v1.Pod,
	mappingTargets map[string]metrictypes.PodMetricTarget,
) ([]*v1.Pod, mappingErrorSummary, error) {
	targetPods := make([]*v1.Pod, 0, len(podToEvictMap))
	var recheckErrors mappingErrorSummary
	for uid, p := range podToEvictMap {
		if ctx != nil && ctx.Err() != nil {
			return nil, recheckErrors, ctx.Err()
		}
		if s.useWholePodRanking {
			// A bounded ranking round does not authorize an obsolete incarnation.
			target, handled, err := s.metaServer.ResolvePodMetricTarget(ctx, p)
			if wholePodMappingInvalid(mappingTargets[uid], target, handled, err) {
				recheckErrors.add(uid, fmt.Errorf("selected whole-Pod mapping changed or became terminal: %v", err))
				continue
			}
		}
		targetPods = append(targetPods, p)
	}
	return targetPods, recheckErrors, nil
}

// GetTopEvictionPods selects host-wide victims for the highest-precedence
// active pressure action (actionEviction > actionReclaimedEviction), enforcing
// cooldown, generation fencing, and fresh detection. When useWholePodRanking is
// true, it ranks across whole-Pod metrics and validates/rechecks Pod-to-cgroup
// mappings; otherwise it falls back to NUMA-local candidate selection.
func (s *SystemPressureEvictionPlugin) GetTopEvictionPods(ctx context.Context, request *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("GetTopEvictionPods got nil request")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	startedAt := time.Now()
	selectionResult := "completed"
	defer func() { recordMemorySelectionStage(s.emitter, "total", selectionResult, startedAt) }()

	if len(request.ActivePods) == 0 {
		general.Warningf("GetTopEvictionPods got empty active pods list")
		return &pluginapi.GetTopEvictionPodsResponse{}, nil
	}

	now := time.Now()
	s.Lock()
	dynamicConfig := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(dynamicConfig)
	if !dynamicConfig.EnableSystemLevelEviction || !s.detectionIsFresh() || !(s.evictionTriggered || s.reclaimedEvictionTriggered) {
		selectionResult = "no_pressure"
		s.Unlock()
		return &pluginapi.GetTopEvictionPodsResponse{}, nil
	}
	if !s.lastEvictionTime.IsZero() && now.Sub(s.lastEvictionTime) < time.Duration(s.coolDownPeriod)*time.Second {
		general.Infof("in eviction cool-down time, skip eviction. now: %s, lastEvictionTime: %s",
			now.String(), s.lastEvictionTime.String())
		selectionResult = "cooldown"
		s.Unlock()
		return &pluginapi.GetTopEvictionPodsResponse{}, nil
	}
	previousEvictionTime := s.lastEvictionTime
	// Reserve selection under the result lock to keep concurrent requests from
	// dispatching the same round. Only a validated nonempty response commits it.
	s.lastEvictionTime = now
	action, generation := s.evictionAction(), s.detectionGeneration
	s.Unlock()
	selectionCommitted := false
	defer func() {
		if !selectionCommitted {
			s.Lock()
			// Do not roll back a newer request's reservation or successful selection.
			if s.lastEvictionTime.Equal(now) {
				s.lastEvictionTime = previousEvictionTime
			}
			s.Unlock()
		}
	}()

	mappingStartedAt := time.Now()
	candidates, targetNumaID, mappingTargets, mappingErrors, err := s.filterEvictionCandidates(ctx, request.ActivePods, dynamicConfig)
	if err != nil {
		selectionResult = "canceled"
		return nil, err
	}
	if err := mappingErrors.err(); err != nil {
		general.Warningf("skip system eviction candidates with unavailable mappings: %v", err)
	}
	recordMemorySelectionStage(s.emitter, "mapping", "completed", mappingStartedAt)
	if ctx != nil && ctx.Err() != nil {
		selectionResult = "canceled"
		return nil, ctx.Err()
	}

	general.Infof("GetTopEvictionPods condition, wholePodRanking=%v, numa=%d, action=%d", s.useWholePodRanking, targetNumaID, action)
	podToEvictMap := make(map[string]*v1.Pod)
	rankingStartedAt := time.Now()
	s.evictionHelper.selectTopNPodsToEvictByMetrics(candidates, request.TopN, targetNumaID, action,
		dynamicConfig.SystemEvictionRankingMetrics, podToEvictMap)
	recordMemorySelectionStage(s.emitter, "ranking", "completed", rankingStartedAt)
	if ctx != nil && ctx.Err() != nil {
		selectionResult = "canceled"
		return nil, ctx.Err()
	}

	targetPods, recheckErrors, err := s.recheckEvictionTargets(ctx, podToEvictMap, mappingTargets)
	if err != nil {
		selectionResult = "canceled"
		return nil, err
	}
	if err := recheckErrors.err(); err != nil {
		general.Warningf("discard system eviction targets after mapping recheck: %v", err)
	}
	if len(targetPods) == 0 {
		switch {
		case len(candidates) == 0 && mappingErrors.err() != nil:
			selectionResult = "mapping_unavailable"
		case recheckErrors.err() != nil:
			selectionResult = "mapping_recheck"
		default:
			selectionResult = "empty_candidates"
		}
	}

	_ = s.emitter.StoreInt64(metricsNameNumberOfTargetPods, int64(len(targetPods)), metrics.MetricTypeNameRaw)

	resp := &pluginapi.GetTopEvictionPodsResponse{
		TargetPods: targetPods,
	}
	if gracePeriod := evictionGracePeriod(dynamicConfig, action); gracePeriod > 0 {
		resp.DeletionOptions = &pluginapi.DeletionOptions{
			GracePeriodSeconds: gracePeriod,
		}
	}

	s.Lock()
	defer s.Unlock()
	currentConfig := s.dynamicConfig.GetDynamicConfiguration()
	s.refreshDetectionConfig(currentConfig)
	configChanged := dynamicConfig != currentConfig
	fresh := false
	if !configChanged {
		fresh = s.detectionIsFresh()
	}
	logSelectionResult := func(committedPods []*v1.Pod) {
		general.Infof("GetTopEvictionPods result, generation=%d action=%d candidates=%d mappingFailures=%d recheckFailures=%d result=%s targetPods=%+v",
			generation, action, len(candidates), len(mappingErrors.causes), len(recheckErrors.causes), selectionResult, native.GetNamespacedNameListFromSlice(committedPods))
	}
	if configChanged || !fresh || generation != s.detectionGeneration {
		switch {
		case configChanged:
			selectionResult = "config_changed"
		case !fresh:
			selectionResult = "detection_stale"
		default:
			selectionResult = "generation_changed"
		}
		logSelectionResult(nil)
		return &pluginapi.GetTopEvictionPodsResponse{}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		selectionResult = "canceled"
		logSelectionResult(nil)
		return nil, ctx.Err()
	}
	selectionCommitted = len(resp.TargetPods) > 0
	logSelectionResult(targetPods)
	return resp, nil
}

func (s *SystemPressureEvictionPlugin) formatSystemPressureDecision(now time.Time) string {
	entries := make([]string, 0, len(s.detectors))
	for i := range s.detectors {
		d := &s.detectors[i]
		if !d.sampled {
			continue
		}
		sampleAgeMs := float64(-1)
		if !d.detail.sampleTime.IsZero() && !now.Before(d.detail.sampleTime) {
			sampleAgeMs = float64(now.Sub(d.detail.sampleTime)) / float64(time.Millisecond)
		}
		entries = append(entries, fmt.Sprintf("{source=%s raw=[%s] threshold=[%s] compensation=[%s] sample_age_ms=%.1f raw_full=%t raw_reclaimed=%t forecast_hit=%t err=%q}",
			d.source, d.detail.raw, d.detail.threshold, d.detail.compensation, sampleAgeMs,
			d.result.fullEviction, d.result.reclaimedEviction, d.forecast.hit, d.detail.err))
	}
	return fmt.Sprintf("system pressure decision generation=%d evictionTriggered=%t reclaimedEvictionTriggered=%t observedFull=%t fullPolicy=%q fullReasons=%v reclaimedPolicy=%q reclaimedReasons=%v sources=[%s]",
		s.detectionGeneration, s.evictionTriggered,
		s.reclaimedEvictionTriggered, s.observedFullMet(),
		s.evictionPolicy.source, s.evictionPolicy.matchingBranchTags(s.fullSignalMet),
		s.reclaimedPolicy.source, s.reclaimedPolicy.matchingBranchTags(s.reclaimedSignalMet),
		strings.Join(entries, " "))
}

func (s *SystemPressureEvictionPlugin) GetEvictPods(_ context.Context, request *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("GetEvictPods got nil request")
	}

	return &pluginapi.GetEvictPodsResponse{}, nil
}
