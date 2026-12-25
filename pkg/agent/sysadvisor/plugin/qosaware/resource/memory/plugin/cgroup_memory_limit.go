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

package plugin

import (
	"bufio"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"

	configv1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/config"
	advisorconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/advisor"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/reclaim"
)

const (
	// CgroupMemoryLimit is the memory advisor plugin name that reconciles
	// memory.max and memory.high for standalone cgroup v2 workload roots.
	CgroupMemoryLimit = "cgroup-memory-limit"

	cgroupMemoryLimitUnlimited = int64(-1)
	defaultMemoryPageSize      = int64(4096)

	metricNameCgroupMemoryLimitTargetMaxBytes  = "cgroup_memory_limit_target_max_bytes"
	metricNameCgroupMemoryLimitTargetHighBytes = "cgroup_memory_limit_target_high_bytes"
	metricNameCgroupMemoryLimitClampedCount    = "cgroup_memory_limit_clamped_count"
	metricNameCgroupMemoryLimitReconcileError  = "cgroup_memory_limit_reconcile_error_count"

	metricTagKeyCgroupPath = "cgroupPath"
	metricTagKeyReason     = "reason"

	clampReasonMinFloor   = "min_floor"
	clampReasonWorkingSet = "working_set"
	clampReasonShrinkStep = "shrink_step"

	errorReasonInvalidPath     = "invalid_path"
	errorReasonConflictReclaim = "conflict_reclaim"
	errorReasonReadFailed      = "read_failed"
	errorReasonNoLimitSpec     = "no_limit_spec"
)

type cgroupMemoryLimitState struct {
	lastAdvisedMax  int64
	lastAdvisedHigh int64
	hasLastAdvised  bool
}

type cgroupMemorySnapshot struct {
	currentBytes      uint64
	inactiveFileBytes uint64
	maxBytes          uint64
	hasMax            bool
}

type cgroupMemoryLimit struct {
	conf       *config.Configuration
	metaReader metacache.MetaReader
	metaServer *metaserver.MetaServer
	emitter    metrics.MetricEmitter

	mu           sync.RWMutex
	advices      []types.ExtraMemoryAdvices
	states       map[string]cgroupMemoryLimitState
	reclaimPaths sets.String

	// Injectable I/O hooks for deterministic unit testing.
	isCgroup2Fn        func() bool
	cgroupExistsFn     func(relPath string) bool
	readCgroupMemoryFn func(relPath string) (cgroupMemorySnapshot, error)
}

// NewCgroupMemoryLimit constructs a MemoryAdvisorPlugin that computes
// memory.max and memory.high ExtraEntries for configured standalone cgroup v2 roots.
// Note that memory.high is only supported on cgroup v2.
func NewCgroupMemoryLimit(conf *config.Configuration, _ interface{}, metaReader metacache.MetaReader,
	metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter,
) MemoryAdvisorPlugin {
	reclaimSet := sets.NewString()
	for _, p := range reclaim.AggregateCgroupPaths() {
		reclaimSet.Insert(path.Clean("/" + p))
	}
	for _, paths := range reclaim.AggregateNumaBindingCgroupPaths() {
		for _, p := range paths {
			reclaimSet.Insert(path.Clean("/" + p))
		}
	}
	return &cgroupMemoryLimit{
		conf:         conf,
		metaReader:   metaReader,
		metaServer:   metaServer,
		emitter:      emitter,
		states:       make(map[string]cgroupMemoryLimitState),
		reclaimPaths: reclaimSet,
	}
}

func (p *cgroupMemoryLimit) isCgroup2() bool {
	if p.isCgroup2Fn != nil {
		return p.isCgroup2Fn()
	}
	return common.CheckCgroup2UnifiedMode()
}

func (p *cgroupMemoryLimit) cgroupExists(relPath string) bool {
	if p.cgroupExistsFn != nil {
		return p.cgroupExistsFn(relPath)
	}
	absPath := common.GetAbsCgroupPath(common.CgroupSubsysMemory, relPath)
	info, err := os.Stat(absPath)
	return err == nil && info.IsDir()
}

func (p *cgroupMemoryLimit) readCgroupMemory(relPath string) (cgroupMemorySnapshot, error) {
	if p.readCgroupMemoryFn != nil {
		return p.readCgroupMemoryFn(relPath)
	}
	return readCgroupV2MemorySnapshot(common.GetAbsCgroupPath(common.CgroupSubsysMemory, relPath))
}

func (p *cgroupMemoryLimit) emitCount(name string, val int64, cgroupPath, reason string) {
	if p.emitter == nil {
		return
	}
	tags := []metrics.MetricTag{{Key: metricTagKeyCgroupPath, Val: cgroupPath}}
	if reason != "" {
		tags = append(tags, metrics.MetricTag{Key: metricTagKeyReason, Val: reason})
	}
	_ = p.emitter.StoreInt64(name, val, metrics.MetricTypeNameCount, tags...)
}

func (p *cgroupMemoryLimit) emitRaw(name string, val int64, cgroupPath string) {
	if p.emitter == nil {
		return
	}
	_ = p.emitter.StoreInt64(name, val, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: metricTagKeyCgroupPath, Val: cgroupPath})
}

func (p *cgroupMemoryLimit) Reconcile(_ *types.MemoryPressureStatus) error {
	if !p.isCgroup2() {
		p.mu.Lock()
		p.advices = nil
		p.mu.Unlock()
		return nil
	}

	dynamicConf := p.conf.GetDynamicConfiguration()
	if dynamicConf == nil || dynamicConf.CgroupMemoryLimitConfiguration == nil {
		p.mu.Lock()
		p.advices = nil
		p.states = make(map[string]cgroupMemoryLimitState)
		p.mu.Unlock()
		return nil
	}
	cfg := dynamicConf.CgroupMemoryLimitConfiguration

	var capacity, pageSize int64
	if p.metaServer != nil && p.metaServer.MetaAgent != nil && p.metaServer.MemoryTopology != nil {
		capacity = int64(p.metaServer.MemoryTopology.NormalMemoryCapacity)
	}
	if p.metaServer != nil && p.metaServer.MetaAgent != nil && p.metaServer.KatalystMachineInfo != nil && p.metaServer.KatalystMachineInfo.PageSize > 0 {
		pageSize = int64(p.metaServer.KatalystMachineInfo.PageSize)
	} else {
		pageSize = defaultMemoryPageSize
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if len(cfg.Entries) == 0 {
		p.advices = nil
		p.states = make(map[string]cgroupMemoryLimitState)
		return nil
	}

	nextAdvices := make([]types.ExtraMemoryAdvices, 0, len(cfg.Entries))
	seenPaths := sets.NewString()
	activePaths := sets.NewString()

	for i := range cfg.Entries {
		entry := cfg.Entries[i]
		relPath, err := advisorconfig.ValidateAndNormalizeCgroupPath(entry.CgroupPath)
		if err != nil {
			general.Errorf("cgroup-memory-limit skip invalid cgroupPath %q: %v", entry.CgroupPath, err)
			p.emitCount(metricNameCgroupMemoryLimitReconcileError, 1, entry.CgroupPath, errorReasonInvalidPath)
			continue
		}
		if p.conflictsWithManagedPaths(relPath, seenPaths) {
			reason := errorReasonConflictReclaim
			if seenPaths.Has(relPath) {
				reason = errorReasonInvalidPath
			}
			general.Errorf("cgroup-memory-limit skip conflicting cgroupPath %q", relPath)
			p.emitCount(metricNameCgroupMemoryLimitReconcileError, 1, relPath, reason)
			continue
		}
		seenPaths.Insert(relPath)

		if !p.cgroupExists(relPath) {
			// Nodes without the target cgroup root (e.g. feature flag off) are silently skipped.
			delete(p.states, relPath)
			continue
		}
		activePaths.Insert(relPath)

		if !entry.EffectiveEnable(cfg.Enable) {
			delete(p.states, relPath)
			if entry.DisableBehavior == configv1alpha1.CgroupMemoryLimitDisableReset {
				nextAdvices = append(nextAdvices, types.ExtraMemoryAdvices{
					CgroupPath: relPath,
					Values: map[string]string{
						string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes): strconv.FormatInt(cgroupMemoryLimitUnlimited, 10),
						string(memoryadvisor.ControlKnobKeyMemoryHigh):         strconv.FormatInt(cgroupMemoryLimitUnlimited, 10),
					},
				})
				p.emitRaw(metricNameCgroupMemoryLimitTargetMaxBytes, cgroupMemoryLimitUnlimited, relPath)
				p.emitRaw(metricNameCgroupMemoryLimitTargetHighBytes, cgroupMemoryLimitUnlimited, relPath)
			}
			continue
		}

		if capacity <= 0 {
			general.Warningf("cgroup-memory-limit skip %q: NormalMemoryCapacity is %d", relPath, capacity)
			continue
		}

		rawTarget, ok := computeTargetMemoryMax(entry, capacity)
		if !ok {
			general.Errorf("cgroup-memory-limit skip %q: no valid upper-bound limit configured", relPath)
			p.emitCount(metricNameCgroupMemoryLimitReconcileError, 1, relPath, errorReasonNoLimitSpec)
			continue
		}

		snap, err := p.readCgroupMemory(relPath)
		if err != nil {
			general.Errorf("cgroup-memory-limit fail-safe skip %q: read cgroup memory failed: %v", relPath, err)
			p.emitCount(metricNameCgroupMemoryLimitReconcileError, 1, relPath, errorReasonReadFailed)
			continue
		}

		prevState := p.states[relPath]
		targetMax, clampedReasons := applyMemoryMaxGuardrails(entry, rawTarget, capacity, pageSize, snap, prevState)
		for _, reason := range clampedReasons {
			p.emitCount(metricNameCgroupMemoryLimitClampedCount, 1, relPath, reason)
		}

		values := map[string]string{
			string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes): strconv.FormatInt(targetMax, 10),
		}
		nextState := cgroupMemoryLimitState{
			lastAdvisedMax: targetMax,
			hasLastAdvised: true,
		}
		p.emitRaw(metricNameCgroupMemoryLimitTargetMaxBytes, targetMax, relPath)

		if targetHigh, hasHigh := computeTargetMemoryHigh(entry, targetMax, pageSize); hasHigh {
			values[string(memoryadvisor.ControlKnobKeyMemoryHigh)] = strconv.FormatInt(targetHigh, 10)
			nextState.lastAdvisedHigh = targetHigh
			p.emitRaw(metricNameCgroupMemoryLimitTargetHighBytes, targetHigh, relPath)
		}

		p.states[relPath] = nextState
		nextAdvices = append(nextAdvices, types.ExtraMemoryAdvices{
			CgroupPath: relPath,
			Values:     values,
		})
	}

	// Prune states for paths that were removed from config.
	for k := range p.states {
		if !activePaths.Has(k) {
			delete(p.states, k)
		}
	}
	p.advices = nextAdvices
	return nil
}

func (p *cgroupMemoryLimit) GetAdvices() types.InternalMemoryCalculationResult {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if len(p.advices) == 0 {
		return types.InternalMemoryCalculationResult{}
	}
	out := make([]types.ExtraMemoryAdvices, 0, len(p.advices))
	for _, a := range p.advices {
		values := make(map[string]string, len(a.Values))
		for k, v := range a.Values {
			values[k] = v
		}
		out = append(out, types.ExtraMemoryAdvices{
			CgroupPath: a.CgroupPath,
			Values:     values,
		})
	}
	return types.InternalMemoryCalculationResult{
		ExtraEntries: out,
	}
}

func (p *cgroupMemoryLimit) conflictsWithManagedPaths(relPath string, seen sets.String) bool {
	for existing := range seen {
		if pathOverlaps(relPath, existing) {
			return true
		}
	}
	for reclaimPath := range p.reclaimPaths {
		if pathOverlaps(relPath, reclaimPath) {
			return true
		}
	}
	return false
}

func pathOverlaps(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

func computeTargetMemoryMax(entry advisorconfig.CgroupMemoryLimitEntryConfig, capacity int64) (int64, bool) {
	found := false
	target := int64(math.MaxInt64)
	consider := func(v int64) {
		if !found || v < target {
			target = v
			found = true
		}
	}
	if entry.ReservedMemory != nil {
		consider(capacity - *entry.ReservedMemory)
	}
	if entry.ReservedMemoryRatio != nil {
		consider(int64(float64(capacity) * (1 - *entry.ReservedMemoryRatio)))
	}
	if entry.MemoryMax != nil {
		consider(*entry.MemoryMax)
	}
	if entry.MemoryMaxRatio != nil {
		consider(int64(float64(capacity) * *entry.MemoryMaxRatio))
	}
	return target, found
}

func applyMemoryMaxGuardrails(
	entry advisorconfig.CgroupMemoryLimitEntryConfig,
	rawTarget, capacity, pageSize int64,
	snap cgroupMemorySnapshot,
	prevState cgroupMemoryLimitState,
) (int64, []string) {
	var reasons []string
	target := rawTarget

	floor := pageSize
	if entry.MinMemoryMax != nil && *entry.MinMemoryMax > floor {
		floor = *entry.MinMemoryMax
	}
	if target < floor {
		target = floor
		reasons = append(reasons, clampReasonMinFloor)
	}
	if target > capacity {
		target = capacity
	}

	if entry.WorkingSetMargin != nil && *entry.WorkingSetMargin > 0 {
		var workingSet int64
		if snap.currentBytes > snap.inactiveFileBytes {
			ws := snap.currentBytes - snap.inactiveFileBytes
			if ws > math.MaxInt64 {
				workingSet = math.MaxInt64
			} else {
				workingSet = int64(ws)
			}
		}
		safeFloor := workingSet + *entry.WorkingSetMargin
		if workingSet > math.MaxInt64-*entry.WorkingSetMargin || safeFloor > capacity {
			safeFloor = capacity
		}
		if target < safeFloor {
			target = safeFloor
			reasons = append(reasons, clampReasonWorkingSet)
		}
	}

	if entry.MaxShrinkBytesPerCycle != nil && *entry.MaxShrinkBytesPerCycle > 0 {
		prevMax := capacity
		switch {
		case prevState.hasLastAdvised && prevState.lastAdvisedMax > 0:
			prevMax = prevState.lastAdvisedMax
		case snap.hasMax && snap.maxBytes > 0 && snap.maxBytes <= math.MaxInt64:
			prevMax = int64(snap.maxBytes)
		}
		if prevMax > *entry.MaxShrinkBytesPerCycle {
			minAllowed := prevMax - *entry.MaxShrinkBytesPerCycle
			if target < minAllowed {
				target = minAllowed
				reasons = append(reasons, clampReasonShrinkStep)
			}
		}
	}

	if target > capacity {
		target = capacity
	}
	target = alignDown(target, pageSize)
	return target, reasons
}

// computeTargetMemoryHigh returns the page-aligned memory.high target.
// memory.high is only supported on cgroup v2.
func computeTargetMemoryHigh(entry advisorconfig.CgroupMemoryLimitEntryConfig, targetMax, pageSize int64) (int64, bool) {
	found := false
	high := int64(math.MaxInt64)
	consider := func(v int64) {
		if !found || v < high {
			high = v
			found = true
		}
	}
	if entry.MemoryHighMargin != nil {
		consider(targetMax - *entry.MemoryHighMargin)
	}
	if entry.MemoryHighRatio != nil {
		consider(int64(float64(targetMax) * *entry.MemoryHighRatio))
	}
	if !found {
		return 0, false
	}
	if high < pageSize {
		high = pageSize
	}
	if high > targetMax {
		high = targetMax
	}
	return alignDown(high, pageSize), true
}

func alignDown(val, pageSize int64) int64 {
	if pageSize <= 0 {
		return val
	}
	aligned := val - val%pageSize
	if aligned < pageSize {
		return pageSize
	}
	return aligned
}

func readCgroupV2MemorySnapshot(absPath string) (cgroupMemorySnapshot, error) {
	var snap cgroupMemorySnapshot
	cur, err := readUintFile(filepath.Join(absPath, "memory.current"))
	if err != nil {
		return snap, err
	}
	snap.currentBytes = cur

	inactiveFile, err := readMemoryStatKey(filepath.Join(absPath, "memory.stat"), "inactive_file")
	if err != nil {
		return snap, err
	}
	snap.inactiveFileBytes = inactiveFile

	maxVal, hasMax, err := readUintOrMaxFile(filepath.Join(absPath, "memory.max"))
	if err != nil {
		return snap, err
	}
	snap.maxBytes = maxVal
	snap.hasMax = hasMax
	return snap, nil
}

func readUintFile(p string) (uint64, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

func readUintOrMaxFile(p string) (uint64, bool, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, false, err
	}
	raw := strings.TrimSpace(string(data))
	if raw == "max" {
		return 0, false, nil
	}
	val, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}

func readMemoryStatKey(p, key string) (uint64, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == key {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, nil
}
