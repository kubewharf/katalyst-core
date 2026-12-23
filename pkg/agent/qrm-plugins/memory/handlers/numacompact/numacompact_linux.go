//go:build linux
// +build linux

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

package numacompact

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	v1 "k8s.io/api/core/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	memconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/compaction"
	coreconfig "github.com/kubewharf/katalyst-core/pkg/config"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	dynamicqrm "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/qrm"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

var (
	// numaLastCompact records, per NUMA node, the compaction state in the current idle period. A
	// NUMA node absent from the map has not been compacted since it last became idle (or has never
	// been observed idle), so it is eligible for the falling-edge compaction. Once compacted, the
	// entry enables periodic THP-order readiness checks while the node stays idle (see
	// doNumaMemCompact). When a business pod is present on a node, its entry is removed so the next
	// idle period triggers a fresh falling-edge compaction.
	numaLastCompact = make(map[int]*numaCompactState)

	numaLastCompactMu sync.RWMutex

	// hostIdle is guarded by numaLastCompactMu. Once the host enters an idle period,
	// another cache drop requires observing online pods first, even if dropping caches failed.
	hostIdle bool

	// A non-nil task remains active until its worker actually returns.
	numaMemCompactTask   *numaCompactTaskState
	numaMemCompactTaskMu sync.Mutex

	// nowFn returns the current time. It is a variable so tests can control the clock.
	nowFn = time.Now

	// dropCachesFn is replaceable so tests never drop caches on the host running the tests.
	dropCachesFn = dropCaches

	// syncFn allows cache-write tests to avoid syncing the host's filesystems.
	syncFn = func() { unix.Sync() }
)

// All fields are guarded by numaMemCompactTaskMu.
type numaCompactTaskState struct {
	startedAt time.Time
	reset     bool
}

type numaCompactState struct {
	compactAt                   time.Time
	postCompactTHPUnusableIndex float64
}

type numaCompactResult struct {
	// initialCompact marks the first compaction in an idle period; periodic retries use false.
	initialCompact                           bool
	costMs                                   int64
	preCompactUnusableIndex                  float64
	postCompactUnusableIndex                 float64
	preCompactTHPOrderPlusFreeSize           uint64
	postCompactTHPOrderPlusFreeSize          uint64
	preCompactTHPOrderPlusFreeSizeAvailable  bool
	postCompactTHPOrderPlusFreeSizeAvailable bool
}

// getNumaLastCompactState returns the idle-compaction state of numaID and whether it has one.
func getNumaLastCompactState(numaID int) (*numaCompactState, bool) {
	numaLastCompactMu.RLock()
	defer numaLastCompactMu.RUnlock()
	state, ok := numaLastCompact[numaID]
	if !ok || state == nil {
		return nil, false
	}
	return state, true
}

// setNumaCompactState records the latest compaction time and its post-compaction THP-order unusable
// index. An invalid index keeps the compaction cooldown effective without reusing an older baseline.
func setNumaCompactState(numaID int, unusableIndex float64) {
	numaLastCompactMu.Lock()
	defer numaLastCompactMu.Unlock()
	numaLastCompact[numaID] = &numaCompactState{
		compactAt:                   nowFn(),
		postCompactTHPUnusableIndex: unusableIndex,
	}
}

// clearNumaCompactState drops the idle-compaction record of numaID (called when a business pod is
// present), so the next idle period triggers a fresh falling-edge compaction.
func clearNumaCompactState(numaID int) {
	numaLastCompactMu.Lock()
	defer numaLastCompactMu.Unlock()
	delete(numaLastCompact, numaID)
}

// clearNumaCompactStates drops all idle-compaction records. This is used while the feature is
// disabled so workload transitions during that period cannot leave stale idle-cycle state behind.
func clearNumaCompactStates() {
	numaLastCompactMu.Lock()
	defer numaLastCompactMu.Unlock()
	numaLastCompact = make(map[int]*numaCompactState)
}

// emitNumaMemCompactError emits a runtime-error metric tagged with the given reason. It is a no-op
// when the emitter is nil.
func emitNumaMemCompactError(emitter metrics.MetricEmitter, reason string) {
	if emitter == nil {
		return
	}
	_ = emitter.StoreInt64(metricNameNumaMemCompactError, 1, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "reason", Val: reason})
}

func reportNumaMemCompactResult(emitter metrics.MetricEmitter, numaID int, result numaCompactResult) {
	compactType := "periodic"
	if result.initialCompact {
		compactType = "initial"
	}
	tags := []metrics.MetricTag{
		{Key: "numa_id", Val: strconv.Itoa(numaID)},
		{Key: "compact_type", Val: compactType},
	}
	_ = emitter.StoreInt64(metricNameMemoryCompact, 1, metrics.MetricTypeNameRaw, tags...)
	_ = emitter.StoreInt64(metricNameMemoryCompactCost, result.costMs, metrics.MetricTypeNameRaw, tags...)

	if result.preCompactUnusableIndex != invalidUnusableIndex &&
		result.postCompactUnusableIndex != invalidUnusableIndex {
		unusableIndexDiff := result.preCompactUnusableIndex - result.postCompactUnusableIndex
		_ = emitter.StoreFloat64(metricNameNumaMemCompactTHPUnusableIndexDiff,
			unusableIndexDiff,
			metrics.MetricTypeNameRaw, tags...)
		general.Infof("NUMA %d memory compaction completed, cost=%dms, pre_thp_unusable_index=%.1f, post_thp_unusable_index=%.1f, diff=%.1f",
			numaID, result.costMs, result.preCompactUnusableIndex, result.postCompactUnusableIndex,
			unusableIndexDiff)
	} else {
		general.Infof("NUMA %d memory compaction completed, cost=%dms", numaID, result.costMs)
	}

	if result.postCompactTHPOrderPlusFreeSizeAvailable {
		_ = emitter.StoreInt64(metricNameNumaMemPostCompactTHPOrderPlusFreeSizeBytes,
			int64(result.postCompactTHPOrderPlusFreeSize), metrics.MetricTypeNameRaw, tags...)
	}
	if result.preCompactTHPOrderPlusFreeSizeAvailable && result.postCompactTHPOrderPlusFreeSizeAvailable {
		freeSizeDiff := int64(result.postCompactTHPOrderPlusFreeSize) -
			int64(result.preCompactTHPOrderPlusFreeSize)
		_ = emitter.StoreInt64(metricNameNumaMemCompactTHPOrderPlusFreeSizeDiffBytes,
			freeSizeDiff,
			metrics.MetricTypeNameRaw, tags...)
		general.Infof("NUMA %d THP-order+ free memory size after compaction: pre=%dB, post=%dB, diff=%dB",
			numaID, result.preCompactTHPOrderPlusFreeSize, result.postCompactTHPOrderPlusFreeSize,
			freeSizeDiff)
	}
}

// getNumaMemCompactConfiguration returns the dynamic NumaMemCompactConfiguration, or nil if the
// dynamic configuration is not available.
func getNumaMemCompactConfiguration(dynamicConf *dynamicconfig.DynamicAgentConfiguration) *dynamicqrm.NumaMemCompactConfiguration {
	if dynamicConf == nil {
		return nil
	}
	conf := dynamicConf.GetDynamicConfiguration()
	if conf == nil {
		return nil
	}
	return conf.NumaMemCompactConfiguration
}

// getMemoryNUMAState returns the memory NUMANodeMap from the memory plugin's readonly state,
// together with whether it was read successfully.
func getMemoryNUMAState() (state.NUMANodeMap, bool) {
	readonlyState, err := state.GetReadonlyState()
	if err != nil || readonlyState == nil {
		general.Errorf("failed to get readonly memory state: %v", err)
		return nil, false
	}
	machineState := readonlyState.GetMachineState()[v1.ResourceMemory]
	if machineState == nil {
		general.Errorf("readonly memory state is missing")
		return nil, false
	}
	return machineState, true
}

// numaHasOnlineBusinessPods reports whether the given NUMA node currently hosts any online
// business pod (shared_cores/dedicated_cores) according to the provided memory NUMANodeMap.
func numaHasOnlineBusinessPods(machineState state.NUMANodeMap, numaID int) bool {
	return machineState[numaID].HasSharedOrDedicatedPods()
}

// hasOnlinePods checks the host's active Pod list for shared_cores/dedicated_cores business pods.
func hasOnlinePods(conf *coreconfig.Configuration, metaServer *metaserver.MetaServer) (bool, error) {
	if conf == nil || conf.QoSConfiguration == nil {
		return false, fmt.Errorf("QoS configuration is missing")
	}
	if metaServer == nil || metaServer.MetaAgent == nil || metaServer.PodFetcher == nil {
		return false, fmt.Errorf("pod fetcher is missing")
	}
	pods, err := metaServer.GetPodList(context.Background(), native.PodIsActive)
	if err != nil {
		return false, fmt.Errorf("get active pod list: %w", err)
	}
	var firstErr error
	for _, pod := range pods {
		qosLevel, err := conf.QoSConfiguration.GetQoSLevelForPod(pod)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("get QoS for pod %s/%s: %w", pod.Namespace, pod.Name, err)
			}
			continue
		}
		if qosLevel == apiconsts.PodAnnotationQoSLevelSharedCores ||
			qosLevel == apiconsts.PodAnnotationQoSLevelDedicatedCores {
			return true, nil
		}
	}
	return false, firstErr
}

// canDropCaches checks the active Pod list and records the host idle
// transition. A true result consumes that transition before caches are actually dropped.
// A known online Pod confirms a busy host even if another Pod has invalid QoS.
// An inconclusive scan leaves the host idle state unchanged.
func canDropCaches(conf *coreconfig.Configuration, metaServer *metaserver.MetaServer,
	emitter metrics.MetricEmitter,
) bool {
	hasOnline, err := hasOnlinePods(conf, metaServer)
	if err != nil {
		general.Errorf("skip dropping host caches: failed to check online pods: %v", err)
		emitNumaMemCompactError(emitter, errReasonCheckOnlinePodsFailed)
		return false
	}

	numaLastCompactMu.Lock()
	defer numaLastCompactMu.Unlock()

	if hasOnline {
		hostIdle = false
		return false
	}
	if hostIdle {
		return false
	}
	hostIdle = true
	return true
}

func dropCaches(value int) error {
	if err := dynamicqrm.ValidateNumaMemCompactDropCacheValue(int64(value)); err != nil {
		return err
	}
	// Flush dirty pages first so drop_caches can reclaim them along with reclaimable slab.
	syncFn()
	return os.WriteFile(filepath.Join(compaction.ProcFSRoot, "sys/vm/drop_caches"), []byte(strconv.Itoa(value)), 0o644)
}

// doNumaMemCompact proactively compacts memory only on NUMA nodes that carry no online business
// (shared_cores/dedicated_cores) pods. The initial idle transition compacts immediately; subsequent
// attempts are gated by degradation from the NUMA node's post-compaction THP-order unusable index.
//
// The policy is edge-triggered with readiness-based maintenance: a NUMA node is compacted once
// right after it becomes idle (falling edge). When periodic compaction is enabled, interval is the
// minimum delay between actual compactions. Once it has elapsed, THP-order readiness is checked on
// every handler cycle and compaction is triggered only when the unusable-index increase from the
// post-compaction baseline exceeds the threshold. When periodic compaction is disabled, the node
// is compacted only once until a business pod is scheduled onto it and leaves again. The memory
// NUMA state is refreshed for each NUMA node so decisions do not rely on a snapshot taken before
// earlier nodes were handled.
// When enabled, caches are dropped only when the entire host first enters an idle period,
// before checking individual NUMA nodes. Periodic compaction does not drop caches again until
// online pods have been observed and the host becomes idle again. A failed cache drop consumes
// the idle transition too and aborts the current scan.
// The active Pod list determines whether the host has online business pods. Pod query or QoS
// errors skip dropping caches while retaining the normal per-NUMA compaction checks.
// It returns whether at least one NUMA node was actually compacted.
func doNumaMemCompact(conf *coreconfig.Configuration, metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter,
	enablePeriodic bool, interval time.Duration, degradedThreshold float64,
	enableDropCache bool, dropCacheValue int,
) bool {
	thpOrder, err := compaction.ReadTHPOrder()
	if err != nil {
		general.Errorf("failed to determine THP order: %v", err)
		emitNumaMemCompactError(emitter, errReasonReadTHPOrder)
		return false
	}

	if enableDropCache {
		// Observe host transitions on every scan, including scans with no eligible NUMA nodes.
		if canDropCaches(conf, metaServer, emitter) {
			err := dropCachesFn(dropCacheValue)
			_ = emitter.StoreInt64(metricNameNumaMemCompactDropCache, 1, metrics.MetricTypeNameRaw,
				metrics.MetricTag{Key: "drop_cache_value", Val: strconv.Itoa(dropCacheValue)},
				metrics.MetricTag{Key: "success", Val: strconv.FormatBool(err == nil)})
			if err != nil {
				general.Errorf("failed to drop host caches on entering idle: %v", err)
				emitNumaMemCompactError(emitter, errReasonDropCacheFailed)
				return false
			}
			general.Infof("host caches dropped on entering idle, drop_caches=%d", dropCacheValue)
		}
	}

	didCompact := false
	for _, numaID := range metaServer.CPUDetails.NUMANodes().ToSliceNoSortInt() {
		machineState, stateOK := getMemoryNUMAState()
		if !stateOK {
			emitNumaMemCompactError(emitter, errReasonReadStateFailed)
			return didCompact
		}
		if machineState[numaID] == nil {
			general.Errorf("skip NUMA %d: memory state is missing", numaID)
			emitNumaMemCompactError(emitter, errReasonReadStateFailed)
			continue
		}

		// A NUMA node hosting online business pods is dirtied: drop its compaction record so
		// the next idle period triggers a fresh falling-edge compaction, and never compact here.
		if numaHasOnlineBusinessPods(machineState, numaID) {
			general.Infof("skip NUMA %d: online business pods present", numaID)
			clearNumaCompactState(numaID)
			continue
		}

		// The NUMA node is idle now. The first idle observation triggers compaction immediately.
		// Afterwards, interval is the minimum delay before another compaction. Once it expires,
		// THP-order readiness is checked on each handler cycle until compaction is needed.
		preCompactUnusableIndex := invalidUnusableIndex
		lastCompact, hasCompacted := getNumaLastCompactState(numaID)
		if hasCompacted {
			if !enablePeriodic || nowFn().Sub(lastCompact.compactAt) < interval {
				continue
			}

			if lastCompact.postCompactTHPUnusableIndex != invalidUnusableIndex {
				unusableIndex, err := compaction.ReadNumaUnusableIndex(numaID, thpOrder)
				if err != nil {
					general.Errorf("failed to check NUMA %d THP-order unusable-index degradation: %v", numaID, err)
					emitNumaMemCompactError(emitter, errReasonReadTHPUnusableIndex)
					continue
				}
				preCompactUnusableIndex = unusableIndex
				unusableIndexDiff := unusableIndex - lastCompact.postCompactTHPUnusableIndex
				degraded := unusableIndexDiff > degradedThreshold
				general.Infof("NUMA %d THP-order unusable index degradation checked: order=%d, index=%.1f, baseline=%.1f, diff=%.1f, threshold=%.1f, degraded=%t",
					numaID, thpOrder, unusableIndex, lastCompact.postCompactTHPUnusableIndex, unusableIndexDiff,
					degradedThreshold, degraded)
				if !degraded {
					continue
				}
			}
		}

		if preCompactUnusableIndex == invalidUnusableIndex {
			unusableIndex, err := compaction.ReadNumaUnusableIndex(numaID, thpOrder)
			if err != nil {
				general.Errorf("failed to read NUMA %d pre-compaction THP-order unusable index: %v", numaID, err)
				emitNumaMemCompactError(emitter, errReasonReadTHPUnusableIndex)
			} else {
				preCompactUnusableIndex = unusableIndex
			}
		}

		preCompactTHPOrderPlusFreeSize, preCompactTHPOrderPlusFreeSizeErr := compaction.ReadNumaFreeMemorySizeAtOrAboveOrder(numaID, thpOrder)
		if preCompactTHPOrderPlusFreeSizeErr != nil {
			general.Errorf("failed to read NUMA %d pre-compaction THP-order+ free memory size: %v",
				numaID, preCompactTHPOrderPlusFreeSizeErr)
			emitNumaMemCompactError(emitter, errReasonReadTHPOrderPlusFreeSize)
		}

		// Compact this NUMA node unless its own kcompactd is busy (R/D state). Emit the
		// per-compaction metrics (tagged with numa_id and compact_type) and record the post-compaction
		// state. Also emit how long the compaction took.
		start := nowFn()
		if compaction.TryCompactNUMANode(numaID) {
			didCompact = true
			costMs := nowFn().Sub(start).Milliseconds()

			postCompactUnusableIndex, err := compaction.ReadNumaUnusableIndex(numaID, thpOrder)
			if err != nil {
				general.Errorf("failed to read NUMA %d post-compaction THP-order unusable index: %v", numaID, err)
				emitNumaMemCompactError(emitter, errReasonReadTHPUnusableIndex)
				postCompactUnusableIndex = invalidUnusableIndex
			}

			setNumaCompactState(numaID, postCompactUnusableIndex)

			postCompactTHPOrderPlusFreeSize, postCompactTHPOrderPlusFreeSizeErr := compaction.ReadNumaFreeMemorySizeAtOrAboveOrder(numaID, thpOrder)
			if postCompactTHPOrderPlusFreeSizeErr != nil {
				general.Errorf("failed to read NUMA %d post-compaction THP-order+ free memory size: %v",
					numaID, postCompactTHPOrderPlusFreeSizeErr)
				emitNumaMemCompactError(emitter, errReasonReadTHPOrderPlusFreeSize)
			}

			reportNumaMemCompactResult(emitter, numaID, numaCompactResult{
				initialCompact:                           !hasCompacted,
				costMs:                                   costMs,
				preCompactUnusableIndex:                  preCompactUnusableIndex,
				postCompactUnusableIndex:                 postCompactUnusableIndex,
				preCompactTHPOrderPlusFreeSize:           preCompactTHPOrderPlusFreeSize,
				postCompactTHPOrderPlusFreeSize:          postCompactTHPOrderPlusFreeSize,
				preCompactTHPOrderPlusFreeSizeAvailable:  preCompactTHPOrderPlusFreeSizeErr == nil,
				postCompactTHPOrderPlusFreeSizeAvailable: postCompactTHPOrderPlusFreeSizeErr == nil,
			})
		}
	}
	return didCompact
}

// reportNumaMemCompactTaskDuration reports the elapsed or final duration of a background scan.
func reportNumaMemCompactTaskDuration(emitter metrics.MetricEmitter, duration time.Duration, status string) {
	_ = emitter.StoreInt64(metricNameNumaMemCompactTaskDurationSeconds,
		int64(duration.Seconds()), metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "status", Val: status})
}

// NumaMemCompact is the periodical handler that proactively compacts memory on idle NUMA nodes.
// It is a standalone feature, independent of the fragmem handler, and is gated only by the
// dynamically configured EnableNumaMemCompact switch (per machine-type via AdminQoSConfiguration).
// It schedules at most one background scan so synchronous compaction never blocks its heartbeat.
func NumaMemCompact(conf *coreconfig.Configuration,
	_ interface{}, dynamicConf *dynamicconfig.DynamicAgentConfiguration,
	emitter metrics.MetricEmitter, metaServer *metaserver.MetaServer,
) {
	general.Infof("NumaMemCompact was called")

	defer func() {
		_ = general.UpdateHealthzStateByError(memconsts.NumaMemCompact, nil)
	}()

	if conf == nil || emitter == nil || metaServer == nil {
		general.Errorf("nil input, conf:%v, emitter:%v, metaServer:%v", conf, emitter, metaServer)
		emitNumaMemCompactError(emitter, errReasonNilInput)
		return
	}

	numaMemCompactConf := getNumaMemCompactConfiguration(dynamicConf)
	if numaMemCompactConf == nil {
		general.Infof("dynamic numa mem compact configuration not found")
		emitNumaMemCompactError(emitter, errReasonDynamicConfMissing)
		return
	}

	// Report whether the feature is currently enabled so it can be observed regardless of the
	// switch state.
	enabledValue := int64(0)
	if numaMemCompactConf.EnableNumaMemCompact {
		enabledValue = 1
	}
	_ = emitter.StoreInt64(metricNameNumaMemCompactEnabled, enabledValue, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "enable", Val: strconv.FormatBool(numaMemCompactConf.EnableNumaMemCompact)})

	numaMemCompactTaskMu.Lock()
	defer numaMemCompactTaskMu.Unlock()

	if numaMemCompactTask != nil {
		reportNumaMemCompactTaskDuration(emitter, time.Since(numaMemCompactTask.startedAt), "ongoing")
	}

	if !numaMemCompactConf.EnableNumaMemCompact {
		general.Infof("NumaMemCompact skipped: EnableNumaMemCompact disabled")
		if numaMemCompactTask != nil {
			numaMemCompactTask.reset = true
		}
		clearNumaCompactStates()
		return
	}

	if numaMemCompactTask != nil {
		return
	}

	numaMemCompactTask = &numaCompactTaskState{
		startedAt: time.Now(),
	}
	interval := numaMemCompactConf.NumaMemCompactInterval
	enablePeriodic := numaMemCompactConf.EnablePeriodicNumaMemCompact
	degradedThreshold := numaMemCompactConf.THPUnusableIndexDegradedThreshold
	enableDropCache := numaMemCompactConf.EnableNumaMemCompactDropCache
	dropCacheValue := numaMemCompactConf.NumaMemCompactDropCacheValue
	go func() {
		didCompact := false
		defer func() {
			numaMemCompactTaskMu.Lock()
			defer numaMemCompactTaskMu.Unlock()
			if didCompact {
				reportNumaMemCompactTaskDuration(emitter, time.Since(numaMemCompactTask.startedAt), "completed")
			}
			// A write finishing after disable must not restore the previous idle-cycle baseline,
			// even if the feature has already been re-enabled while that write was in flight.
			if numaMemCompactTask.reset {
				clearNumaCompactStates()
			}
			numaMemCompactTask = nil
		}()
		didCompact = doNumaMemCompact(conf, metaServer, emitter, enablePeriodic, interval, degradedThreshold, enableDropCache, dropCacheValue)
	}()
}
