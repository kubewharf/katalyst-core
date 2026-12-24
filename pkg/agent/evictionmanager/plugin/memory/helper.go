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
	"strconv"
	"time"

	v1 "k8s.io/api/core/v1"

	"github.com/kubewharf/katalyst-core/pkg/config"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/helper"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

// eviction scope related variables
// actionReclaimedEviction for reclaimed_cores, while actionEviction for all pods
const (
	actionNoop = iota
	actionReclaimedEviction
	actionEviction

	healthCheckTimeout = 1 * time.Minute
)

// control-related variables
const nonExistNumaID = -1

const (
	metricsNameFetchMetricError   = "fetch_metric_error_count"
	metricsNameNumberOfTargetPods = "number_of_target_pods_raw"
	metricsNameThresholdMet       = "threshold_met_count"
	metricsNameNumaMetric         = "numa_metric_raw"
	metricsNameSystemMetric       = "system_metric_raw"
	// metricsNameReclaimedMemorySafeZoneGateDecision is the dedicated, bounded
	// metric for the reclaimed-memory NUMA safe-zone gate. It records every gate
	// decision (skip vs. fall back to regular eviction) including its own fetch /
	// QoS failures, so gate errors are NOT routed to the shared generic
	// fetch_metric_error_count. gate_state, gate_decision and gate_reason are
	// drawn from fixed small sets to keep tag cardinality low. The metric only
	// describes the safe-zone gate's own decision; it never means the whole
	// eviction is suppressed.
	metricsNameReclaimedMemorySafeZoneGateDecision = "reclaimed_memory_safe_zone_gate_decision_count"

	metricsTagKeyEvictionScope  = "eviction_scope"
	metricsTagKeyDetectionLevel = "detection_level"
	metricsTagKeyNumaID         = "numa_id"
	metricsTagKeyAction         = "action"
	metricsTagKeyMetricName     = "metric_name"
	metricsTagKeyGateState      = "gate_state"
	metricsTagKeyGateDecision   = "gate_decision"
	metricsTagKeyGateReason     = "gate_reason"

	metricsTagValueDetectionLevelNuma             = "numa"
	metricsTagValueDetectionLevelSystem           = "system"
	metricsTagValueActionReclaimedEviction        = "reclaimed_eviction"
	metricsTagValueActionEviction                 = "eviction"
	metricsTagValueNumaFreeBelowWatermarkTimes    = "numa_free_below_watermark_times"
	metricsTagValueSystemKswapdDiff               = "system_kswapd_diff"
	metricsTagValueSystemKswapdRateExceedDuration = "system_kswapd_rate_exceed_duration"

	// Fixed low-cardinality safe-zone gate states, derived from the
	// (EnableReclaimedMemorySafeZoneGate bool, ReclaimedMemoryUsageRatioThreshold)
	// state machine rather than from raw config strings.
	metricsTagValueGateStateClosed     = "closed"
	metricsTagValueGateStateAutoShadow = "auto_shadow"
	metricsTagValueGateStateEnabled    = "enabled"

	// Fixed low-cardinality safe-zone gate decisions.
	metricsTagValueGateDecisionSkip  = "skip"
	metricsTagValueGateDecisionEvict = "evict"
)

const (
	errMsgCheckReclaimedPodFailed = "failed to check reclaimed pod, pod: %s/%s, err: %v"
)

// EvictionHelper is a general tool collection for all memory eviction plugin
type EvictionHelper struct {
	metaServer                     *metaserver.MetaServer
	emitter                        metrics.MetricEmitter
	reclaimedPodFilter             func(pod *v1.Pod) (bool, error)
	podSaleModeAnnotationKeyGetter native.PodSaleModeAnnotationKeyGetter
}

func NewEvictionHelper(emitter metrics.MetricEmitter, metaServer *metaserver.MetaServer, conf *config.Configuration) *EvictionHelper {
	return &EvictionHelper{
		metaServer:                     metaServer,
		emitter:                        emitter,
		reclaimedPodFilter:             conf.CheckReclaimedQoSForPod,
		podSaleModeAnnotationKeyGetter: conf.GenericConfiguration,
	}
}

func (e *EvictionHelper) selectTopNPodsToEvictByMetrics(activePods []*v1.Pod, topN uint64, numaID,
	action int, rankingMetrics []string, podToEvictMap map[string]*v1.Pod,
) {
	filteredPods := e.filterPods(activePods, action)
	if filteredPods != nil {
		// Materialize each numeric key once. A sort comparator must not read a
		// changing MetricStore or resolve the same mapping O(n log n) times.
		metricStartedAt := time.Now()
		values := e.collectRankingMetricValues(filteredPods, rankingMetrics, numaID)
		recordMemorySelectionStage(e.emitter, "metric_collect", "completed", metricStartedAt)
		sortStartedAt := time.Now()
		topNPods := native.NewPodSourceList(filteredPods).
			Sort(e.getEvictionCmpFuncsWithValues(rankingMetrics, numaID, values)...).
			TopN(topN)
		recordMemorySelectionStage(e.emitter, "sort", "completed", sortStartedAt)
		for _, pod := range topNPods {
			podToEvictMap[string(pod.UID)] = pod
		}
	}
}

func (e *EvictionHelper) filterPods(pods []*v1.Pod, action int) []*v1.Pod {
	switch action {
	case actionReclaimedEviction:
		return native.FilterPods(pods, e.reclaimedPodFilter)
	case actionEviction:
		return pods
	default:
		return nil
	}
}

type rankingMetricValue struct {
	value float64
	err   error
}

// podRankingCmpFunc is the single classification point for metadata keys.
// A nil comparator means the key is supplied by MetricsFetcher and must be
// materialized before sorting, including newly added numeric metrics.
func (e *EvictionHelper) podRankingCmpFunc(metric string) general.CmpFunc {
	switch metric {
	case evictionconfig.FakeMetricQoSLevel:
		return func(s1, s2 interface{}) int {
			p1, p2 := s1.(*v1.Pod), s2.(*v1.Pod)
			isReclaimedPod1, err1 := e.reclaimedPodFilter(p1)
			if err1 != nil {
				general.Errorf(errMsgCheckReclaimedPodFailed, p1.Namespace, p1.Name, err1)
			}
			isReclaimedPod2, err2 := e.reclaimedPodFilter(p2)
			if err2 != nil {
				general.Errorf(errMsgCheckReclaimedPodFailed, p2.Namespace, p2.Name, err2)
			}
			if err1 != nil || err2 != nil {
				return general.CmpError(err1, err2)
			}
			return general.CmpBool(isReclaimedPod1, isReclaimedPod2)
		}
	case evictionconfig.FakeMetricNativeQoS:
		return native.PodNativeQoSCmpFunc
	case evictionconfig.FakeMetricPriority:
		return general.ReverseCmpFunc(native.PodPriorityCmpFunc)
	case evictionconfig.FakeMetricSaleMode:
		return native.NewPodSaleModeCmpFunc(e.podSaleModeAnnotationKey())
	default:
		return nil
	}
}

func (e *EvictionHelper) collectRankingMetricValues(pods []*v1.Pod, rankingMetrics []string, numaID int) map[string]map[string]rankingMetricValue {
	values := make(map[string]map[string]rankingMetricValue, len(rankingMetrics))
	for _, metric := range rankingMetrics {
		if e.podRankingCmpFunc(metric) != nil || values[metric] != nil {
			continue
		}
		values[metric] = make(map[string]rankingMetricValue, len(pods))
		for _, p := range pods {
			v, err := helper.GetPodMetric(e.metaServer.MetricsFetcher, e.emitter, p, metric, numaID)
			values[metric][string(p.UID)] = rankingMetricValue{value: v, err: err}
		}
	}
	return values
}

// getEvictionCmpFuncs returns comparators in the configured metric order.

func (e *EvictionHelper) getEvictionCmpFuncs(rankingMetrics []string, numaID int) []general.CmpFunc {
	return e.getEvictionCmpFuncsWithValues(rankingMetrics, numaID, nil)
}

func (e *EvictionHelper) getEvictionCmpFuncsWithValues(rankingMetrics []string, numaID int, values map[string]map[string]rankingMetricValue) []general.CmpFunc {
	cmpFuncs := make([]general.CmpFunc, 0, len(rankingMetrics))

	for _, m := range rankingMetrics {
		if cmp := e.podRankingCmpFunc(m); cmp != nil {
			cmpFuncs = append(cmpFuncs, cmp)
			continue
		}
		currentMetric := m
		cmpFuncs = append(cmpFuncs, func(s1, s2 interface{}) int {
			p1, p2 := s1.(*v1.Pod), s2.(*v1.Pod)
			var p1Metric, p2Metric float64
			var p1Err, p2Err error
			if samples := values[currentMetric]; samples != nil {
				p1Value, p2Value := samples[string(p1.UID)], samples[string(p2.UID)]
				p1Metric, p1Err, p2Metric, p2Err = p1Value.value, p1Value.err, p2Value.value, p2Value.err
			} else {
				p1Metric, p1Err = helper.GetPodMetric(e.metaServer.MetricsFetcher, e.emitter, p1, currentMetric, numaID)
				p2Metric, p2Err = helper.GetPodMetric(e.metaServer.MetricsFetcher, e.emitter, p2, currentMetric, numaID)
			}
			p1Found := p1Err == nil
			p2Found := p2Err == nil
			if !p1Found || !p2Found {
				_ = e.emitter.StoreInt64(metricsNameFetchMetricError, 1, metrics.MetricTypeNameCount,
					metrics.ConvertMapToTags(map[string]string{
						metricsTagKeyNumaID: strconv.Itoa(numaID),
					})...)
				// prioritize evicting the pod for which no stats were found
				return general.CmpBool(!p1Found, !p2Found)
			}

			// prioritize evicting the pod whose metric value is greater
			return general.CmpFloat64(p1Metric, p2Metric)
		})
	}

	return cmpFuncs
}

func (e *EvictionHelper) podSaleModeAnnotationKey() string {
	if e.podSaleModeAnnotationKeyGetter == nil {
		return ""
	}

	return e.podSaleModeAnnotationKeyGetter.GetPodSaleModeAnnotationKey()
}

// getCandidates returns pods which use memory more than minimumUsageThreshold.
func (e *EvictionHelper) getCandidates(pods []*v1.Pod, numaID int, minimumUsageThreshold float64) []*v1.Pod {
	result := make([]*v1.Pod, 0, len(pods))
	for i := range pods {
		pod := pods[i]
		totalMem, totalMemErr := helper.GetNumaMetric(e.metaServer.MetricsFetcher, e.emitter,
			consts.MetricMemTotalNuma, numaID)
		if totalMemErr != nil {
			continue
		}
		usedMem, usedMemErr := helper.GetPodMetric(e.metaServer.MetricsFetcher, e.emitter, pod,
			consts.MetricsMemTotalPerNumaContainer, numaID)
		if usedMemErr != nil {
			continue
		}

		if totalMem <= 0 {
			continue
		}

		usedMemRatio := usedMem / totalMem
		if usedMemRatio < minimumUsageThreshold {
			general.Infof("pod %v/%v memory usage on numa %v is %v, which is lower than threshold %v, "+
				"ignore it", pod.Namespace, pod.Name, numaID, usedMemRatio, minimumUsageThreshold)
			continue
		}

		result = append(result, pod)
	}

	return result
}
