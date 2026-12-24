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
	"path/filepath"
	"sort"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

type workloadPressureDomain uint8

const (
	workloadDomainNone workloadPressureDomain = 0
	workloadDomainRoot workloadPressureDomain = 1 << iota
	workloadDomainHost
	workloadDomainBoth = workloadDomainRoot | workloadDomainHost
)

func (d workloadPressureDomain) String() string {
	switch d {
	case workloadDomainRoot:
		return "root_local"
	case workloadDomainHost:
		return "host_global"
	case workloadDomainBoth:
		return "both"
	default:
		return "none"
	}
}

type workloadHostMemorySample struct {
	at           time.Time
	availBytes   uint64
	totalBytes   uint64
	pgscanKswapd uint64
	pgscanDirect uint64
}

type workloadLeafBaseline struct {
	inode       os.FileInfo
	at          time.Time
	psi         cgroupPSISample
	eventsLocal cgroupMemoryEventsLocal
}

type workloadPSIRootBaseline struct {
	rootInfo      os.FileInfo
	at            time.Time
	snap          cgroupMemorySnapshot
	gateOpenAt    time.Time
	leafBaselines map[string]workloadLeafBaseline
}

func (b workloadPSIRootBaseline) clone() workloadPSIRootBaseline {
	out := b
	if b.leafBaselines != nil {
		out.leafBaselines = make(map[string]workloadLeafBaseline, len(b.leafBaselines))
		for k, v := range b.leafBaselines {
			out.leafBaselines[k] = v
		}
	}
	return out
}

type workloadPSIState struct {
	since, lastSample time.Time
	rootInfo          os.FileInfo
	some, full        int
	duration          int
}

type workloadPSITarget struct {
	pod    *v1.Pod
	path   string
	target *metrictypes.PodMetricTarget
}

type gatedRootContext struct {
	info                 os.FileInfo
	domain               workloadPressureDomain
	rootSomeFrac         float64
	rootFullFrac         float64
	rootWSBytes          uint64
	rootAvailBytes       uint64
	rootLimitBytes       uint64
	rootEventsLocalDelta uint64
}

func normalizeWorkloadMemoryPSIConfig(cfg staticconfig.WorkloadMemoryPSIConfiguration) staticconfig.WorkloadMemoryPSIConfiguration {
	def := staticconfig.DefaultWorkloadMemoryPSIConfiguration()
	if cfg.RootLowAvailableMaxBytes <= 0 {
		cfg.RootLowAvailableMaxBytes = def.RootLowAvailableMaxBytes
	}
	if !(cfg.RootLowAvailableCapacityFraction > 0 && cfg.RootLowAvailableCapacityFraction <= 1) {
		cfg.RootLowAvailableCapacityFraction = def.RootLowAvailableCapacityFraction
	}
	if cfg.HostLowAvailableMaxBytes <= 0 {
		cfg.HostLowAvailableMaxBytes = def.HostLowAvailableMaxBytes
	}
	if !(cfg.HostLowAvailableCapacityFraction > 0 && cfg.HostLowAvailableCapacityFraction <= 1) {
		cfg.HostLowAvailableCapacityFraction = def.HostLowAvailableCapacityFraction
	}
	if cfg.MinPods <= 0 {
		cfg.MinPods = def.MinPods
	}
	if cfg.MaxRequiredPods <= 0 {
		cfg.MaxRequiredPods = def.MaxRequiredPods
	}
	if cfg.MinPods > cfg.MaxRequiredPods {
		cfg.MaxRequiredPods = cfg.MinPods
	}
	if !(cfg.MinPressuredRatio > 0 && cfg.MinPressuredRatio <= 1) {
		cfg.MinPressuredRatio = def.MinPressuredRatio
	}
	if !(cfg.LeafMinSomeStallFraction > 0 && cfg.LeafMinSomeStallFraction <= 1) {
		cfg.LeafMinSomeStallFraction = def.LeafMinSomeStallFraction
	}
	if !(cfg.LeafMinFullStallFraction > 0 && cfg.LeafMinFullStallFraction <= 1) {
		cfg.LeafMinFullStallFraction = def.LeafMinFullStallFraction
	}
	if !(cfg.LeafSelfLimitUsageFraction > 0 && cfg.LeafSelfLimitUsageFraction <= 1) {
		cfg.LeafSelfLimitUsageFraction = def.LeafSelfLimitUsageFraction
	}
	if !(cfg.MaxLeafErrorFraction > 0 && cfg.MaxLeafErrorFraction <= 1) {
		cfg.MaxLeafErrorFraction = def.MaxLeafErrorFraction
	}
	return cfg
}

func (s *SystemPressureEvictionPlugin) effectiveWorkloadPSIConfig() staticconfig.WorkloadMemoryPSIConfiguration {
	return normalizeWorkloadMemoryPSIConfig(s.workloadPSIConfig)
}

func (s *SystemPressureEvictionPlugin) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *SystemPressureEvictionPlugin) rootReader() func(string) (cgroupMemorySnapshot, error) {
	if s.readWorkloadRoot != nil {
		return s.readWorkloadRoot
	}
	return readWorkloadRootSnapshot
}

func (s *SystemPressureEvictionPlugin) leafReader() func(string) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
	if s.readWorkloadLeaf != nil {
		return s.readWorkloadLeaf
	}
	return readWorkloadLeafSnapshot
}

func (s *SystemPressureEvictionPlugin) leafUsageReader() func(string) (cgroupMemoryUsage, error) {
	if s.readWorkloadLeafUsage != nil {
		return s.readWorkloadLeafUsage
	}
	return readCgroupMemoryUsage
}

func (s *SystemPressureEvictionPlugin) hostMemoryReader() func() (workloadHostMemorySample, error) {
	if s.readWorkloadHostMemory != nil {
		return s.readWorkloadHostMemory
	}
	return readSystemWorkloadHostMemory
}

func psiPathContains(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (s *SystemPressureEvictionPlugin) psiTargets(ctx context.Context) ([]workloadPSITarget, error) {
	fetcher := s.metaServer.PodFetcher
	if fetcher == nil {
		return nil, fmt.Errorf("PSI Pod source is unavailable")
	}
	pods, err := fetcher.GetPodList(ctx, native.PodIsActive)
	if err != nil {
		return nil, err
	}
	var mappingErrors mappingErrorSummary
	targets := make([]workloadPSITarget, 0, len(pods))
	for _, p := range pods {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p == nil {
			continue
		}
		target, handled, resolveErr := s.metaServer.ResolvePodMetricTarget(ctx, p)
		if resolveErr != nil {
			mappingErrors.add(string(p.UID), resolveErr)
			continue
		}
		if handled {
			if target.Pod == nil || target.Pod.UID != p.UID || target.CgroupPath == "" {
				mappingErrors.add(string(p.UID), fmt.Errorf("PSI target identity is incomplete"))
				continue
			}
			targets = append(targets, workloadPSITarget{pod: p, path: common.GetAbsCgroupPath(common.CgroupSubsysMemory, target.CgroupPath), target: &target})
			continue
		}
		qos, qosErr := s.qosConf.GetQoSLevelForPod(p)
		if qosErr != nil {
			// Keep the pre-existing tolerance: a malformed annotation is logged,
			// not promoted into a per-cycle heartbeat failure.
			general.Errorf("get qos level failed for pod %+v/%+v, skip PSI, err: %v", p.Namespace, p.Name, qosErr)
			continue
		}
		path, e := common.GetPodAbsCgroupPath(common.CgroupSubsysMemory, string(p.UID))
		if e != nil {
			if s.supportedQosLevels.Has(qos) {
				mappingErrors.add(string(p.UID), fmt.Errorf("PSI Pod path: %w", e))
			}
			continue
		}
		targets = append(targets, workloadPSITarget{pod: p, path: path})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return targets, mappingErrors.err()
}

func (s *SystemPressureEvictionPlugin) readWorkloadRootWithBefore(path string, before os.FileInfo) (cgroupMemorySnapshot, os.FileInfo, error) {
	snap, err := s.rootReader()(path)
	if err != nil {
		return cgroupMemorySnapshot{}, nil, err
	}
	after, err := s.statCgroup(path)
	if err != nil {
		return cgroupMemorySnapshot{}, nil, err
	}
	if !os.SameFile(before, after) {
		return cgroupMemorySnapshot{}, nil, fmt.Errorf("PSI root cgroup %s changed during read", path)
	}
	return snap, after, nil
}

// readTargetWorkloadLeaf verifies both Pod-to-cgroup mapping and directory inode
// identity around the leaf read so a recycled path never inherits old counters.
func (s *SystemPressureEvictionPlugin) readTargetWorkloadLeaf(ctx context.Context, t workloadPSITarget) (cgroupPSISample, cgroupMemoryEventsLocal, os.FileInfo, error) {
	checkMapping := func() error {
		if t.target == nil {
			return nil
		}
		current, handled, err := s.metaServer.ResolvePodMetricTarget(ctx, t.pod)
		if err != nil {
			return err
		}
		if !handled || !t.target.SameMapping(current) {
			return fmt.Errorf("PSI target %s mapping changed", t.pod.UID)
		}
		return nil
	}
	if err := checkMapping(); err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, err
	}
	before, err := s.statCgroup(t.path)
	if err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, err
	}
	psi, ev, err := s.leafReader()(t.path)
	if err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, err
	}
	after, err := s.statCgroup(t.path)
	if err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, err
	}
	if !os.SameFile(before, after) {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, fmt.Errorf("PSI leaf cgroup %s changed during read", t.path)
	}
	if err := checkMapping(); err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil, err
	}
	return psi, ev, after, nil
}

func (s *SystemPressureEvictionPlugin) updateHostMemoryGate(cfg staticconfig.WorkloadMemoryPSIConfiguration, maxGap time.Duration) (bool, error) {
	sample, err := s.hostMemoryReader()()
	if err != nil {
		s.workloadHostBaseline = nil
		return false, err
	}
	if sample.at.IsZero() || sample.totalBytes == 0 || sample.availBytes > sample.totalBytes {
		s.workloadHostBaseline = nil
		return false, fmt.Errorf("invalid workload host memory sample")
	}
	prev := s.workloadHostBaseline
	s.workloadHostBaseline = &sample
	if prev == nil {
		return false, nil
	}
	dt := sample.at.Sub(prev.at)
	if dt <= 0 || dt > maxGap || sample.totalBytes != prev.totalBytes ||
		sample.pgscanKswapd < prev.pgscanKswapd || sample.pgscanDirect < prev.pgscanDirect {
		return false, nil
	}
	lowAvail := math.Min(float64(cfg.HostLowAvailableMaxBytes), float64(sample.totalBytes)*cfg.HostLowAvailableCapacityFraction)
	pgscanDelta := (sample.pgscanKswapd - prev.pgscanKswapd) + (sample.pgscanDirect - prev.pgscanDirect)
	return float64(sample.availBytes) < lowAvail && pgscanDelta > 0, nil
}

// detectWorkloadMemPSI runs the 3-stage dual-domain workload-mem-psi pipeline:
//
//  1. O(1) root and host pre-gate: compute per-root Δtotal PSI fractions and
//     open the gate only when root PSI crosses its threshold AND either the
//     root-local domain (workingSet close to effective limit plus local events,
//     pgscan, or full stall) or host-global domain (MemAvailable below threshold
//     plus positive kswapd/direct pgscan delta) is active. Un-gated roots skip
//     all leaf cgroup reads and clear their leaf baselines/timers.
//  2. Leaf attribution & anti-dilution (evaluateWorkloadPSI): exclude
//     self-limited leaves lazily, tolerate transient churn up to
//     MaxLeafErrorFraction, and require clamped-ratio + P50 stall confirmation.
//  3. Sustained escalation: 1x MemPressureDuration triggers reclaimedEviction
//     and 3x triggers fullEviction, both host-wide with a node MemoryPressure
//     taint.
func (s *SystemPressureEvictionPlugin) detectWorkloadMemPSI(ctx context.Context) (systemPressureResult, error) {
	var result systemPressureResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !common.CheckCgroup2UnifiedMode() {
		s.workloadPSIStates = nil
		s.workloadPSIBaselines = nil
		s.workloadHostBaseline = nil
		return result, nil
	}
	cfg := s.effectiveWorkloadPSIConfig()
	now := s.now()
	maxGap := time.Duration(syncTolerationTurns) * s.syncPeriod
	roots := s.workloadPaths

	// Drop timers and baselines for roots that are no longer configured.
	states := make(map[string]workloadPSIState, len(roots))
	baselines := make(map[string]workloadPSIRootBaseline, len(roots))
	for _, root := range roots {
		if state, ok := s.workloadPSIStates[root]; ok {
			states[root] = state
		}
		if base, ok := s.workloadPSIBaselines[root]; ok {
			baselines[root] = base
		}
	}
	s.workloadPSIStates = states
	s.workloadPSIBaselines = baselines

	var errs []error
	hostGateOpen, hostErr := s.updateHostMemoryGate(cfg, maxGap)
	if hostErr != nil {
		errs = append(errs, hostErr)
	}

	rootSomeThresh := float64(s.memSomeThreshold) / 100.0
	rootFullThresh := float64(s.memFullThreshold) / 100.0

	gated := make(map[string]gatedRootContext, len(roots))
	var maxRootSomeFrac, maxRootFullFrac float64
	var missingRoots []string
	existingRoots := 0

	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		before, e := s.statCgroup(root)
		if errors.Is(e, os.ErrNotExist) {
			delete(s.workloadPSIStates, root)
			delete(s.workloadPSIBaselines, root)
			missingRoots = append(missingRoots, root)
			continue
		}
		existingRoots++
		if e != nil {
			delete(s.workloadPSIStates, root)
			delete(s.workloadPSIBaselines, root)
			errs = append(errs, fmt.Errorf("PSI root %s: %w", root, e))
			continue
		}
		snap, after, e := s.readWorkloadRootWithBefore(root, before)
		if e != nil {
			delete(s.workloadPSIStates, root)
			delete(s.workloadPSIBaselines, root)
			errs = append(errs, fmt.Errorf("PSI root %s: %w", root, e))
			continue
		}
		prevBase, hasPrev := s.workloadPSIBaselines[root]
		dt := now.Sub(prevBase.at)
		validPrev := hasPrev && prevBase.rootInfo != nil && os.SameFile(prevBase.rootInfo, after) &&
			dt > 0 && dt <= maxGap &&
			snap.psi.someTotalUS >= prevBase.snap.psi.someTotalUS &&
			snap.psi.fullTotalUS >= prevBase.snap.psi.fullTotalUS &&
			snap.eventsLocal.high >= prevBase.snap.eventsLocal.high &&
			snap.eventsLocal.max >= prevBase.snap.eventsLocal.max &&
			snap.eventsLocal.oom >= prevBase.snap.eventsLocal.oom &&
			snap.stat.pgscan >= prevBase.snap.stat.pgscan
		if !validPrev {
			s.workloadPSIBaselines[root] = workloadPSIRootBaseline{
				rootInfo: after,
				at:       now,
				snap:     snap,
			}
			delete(s.workloadPSIStates, root)
			continue
		}

		dtSec := dt.Seconds()
		rootSomeFrac := float64(snap.psi.someTotalUS-prevBase.snap.psi.someTotalUS) / (dtSec * 1e6)
		rootFullFrac := float64(snap.psi.fullTotalUS-prevBase.snap.psi.fullTotalUS) / (dtSec * 1e6)
		rootEventsDelta := (snap.eventsLocal.high - prevBase.snap.eventsLocal.high) +
			(snap.eventsLocal.max - prevBase.snap.eventsLocal.max) +
			(snap.eventsLocal.oom - prevBase.snap.eventsLocal.oom)
		rootPgscanDelta := snap.stat.pgscan - prevBase.snap.stat.pgscan
		if rootSomeFrac > maxRootSomeFrac {
			maxRootSomeFrac = rootSomeFrac
		}
		if rootFullFrac > maxRootFullFrac {
			maxRootFullFrac = rootFullFrac
		}

		var rootWS, rootAvail, rootLimit uint64
		rootLocalOpen := false
		if snap.usage.hasLimit && snap.usage.effectiveLimit > 0 {
			rootLimit = snap.usage.effectiveLimit
			if snap.usage.currentBytes > snap.stat.inactiveFile {
				rootWS = snap.usage.currentBytes - snap.stat.inactiveFile
			}
			if rootLimit > rootWS {
				rootAvail = rootLimit - rootWS
			}
			rootLowAvail := math.Min(float64(cfg.RootLowAvailableMaxBytes), float64(rootLimit)*cfg.RootLowAvailableCapacityFraction)
			rootLocalOpen = float64(rootAvail) < rootLowAvail &&
				(rootEventsDelta > 0 || rootPgscanDelta > 0 || rootFullFrac >= rootFullThresh)
		}

		domain := workloadDomainNone
		if rootLocalOpen {
			domain |= workloadDomainRoot
		}
		if hostGateOpen {
			domain |= workloadDomainHost
		}
		rootPSIOpen := rootSomeFrac >= rootSomeThresh || rootFullFrac >= rootFullThresh

		nextBase := prevBase
		nextBase.rootInfo = after
		nextBase.at = now
		nextBase.snap = snap
		if !rootPSIOpen || domain == workloadDomainNone {
			nextBase.leafBaselines = nil
			nextBase.gateOpenAt = time.Time{}
			s.workloadPSIBaselines[root] = nextBase
			delete(s.workloadPSIStates, root)
			continue
		}
		s.workloadPSIBaselines[root] = nextBase
		gated[root] = gatedRootContext{
			info:                 after,
			domain:               domain,
			rootSomeFrac:         rootSomeFrac,
			rootFullFrac:         rootFullFrac,
			rootWSBytes:          rootWS,
			rootAvailBytes:       rootAvail,
			rootLimitBytes:       rootLimit,
			rootEventsLocalDelta: rootEventsDelta,
		}
	}

	if existingRoots == 0 && len(missingRoots) > 0 {
		errs = append(errs, fmt.Errorf("no configured PSI workload roots exist: %s", strings.Join(missingRoots, ", ")))
	}
	rawDetail := fmt.Sprintf("roots=%d gated_roots=%d host_gate=%t max_root_some=%.4f max_root_full=%.4f",
		len(roots), len(gated), hostGateOpen, maxRootSomeFrac, maxRootFullFrac)
	if len(missingRoots) > 0 {
		rawDetail += fmt.Sprintf(" missing_roots=%d", len(missingRoots))
	}
	s.currentSourceDetail = systemPressureSourceDetail{
		raw: rawDetail,
		threshold: fmt.Sprintf("some=%.4f full=%.4f min_pods=%d max_req=%d ratio=%.3f duration_s=%d",
			rootSomeThresh, rootFullThresh, cfg.MinPods, cfg.MaxRequiredPods, cfg.MinPressuredRatio, s.memPressureDuration),
		sampleTime: now,
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(gated) == 0 {
		return result, utilerrors.NewAggregate(errs)
	}

	targets, e := s.psiTargets(ctx)
	if e != nil {
		for root := range gated {
			delete(s.workloadPSIStates, root)
			if base, ok := s.workloadPSIBaselines[root]; ok {
				base.leafBaselines = nil
				base.gateOpenAt = time.Time{}
				s.workloadPSIBaselines[root] = base
			}
		}
		errs = append(errs, e)
		return result, utilerrors.NewAggregate(errs)
	}
	groups := make(map[string][]workloadPSITarget, len(gated))
	seenUID := make(map[string]bool, len(targets))
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return systemPressureResult{}, err
		}
		if seenUID[string(t.pod.UID)] {
			for root := range gated {
				delete(s.workloadPSIStates, root)
				if base, ok := s.workloadPSIBaselines[root]; ok {
					base.leafBaselines = nil
					base.gateOpenAt = time.Time{}
					s.workloadPSIBaselines[root] = base
				}
			}
			return result, fmt.Errorf("duplicate PSI target UID %s", t.pod.UID)
		}
		seenUID[string(t.pod.UID)] = true
		for _, root := range roots {
			if _, ok := gated[root]; !ok {
				continue
			}
			if root != t.path && psiPathContains(root, t.path) {
				groups[root] = append(groups[root], t)
				break
			}
		}
	}

	var evaluated []string
	for _, root := range roots {
		g, ok := gated[root]
		if !ok {
			continue
		}
		prevRaw := s.currentSourceDetail.raw
		s.currentSourceDetail.raw = ""
		pressure, e := s.evaluateWorkloadPSI(ctx, root, g, groups[root], now, cfg)
		if s.currentSourceDetail.raw != "" {
			evaluated = append(evaluated, s.currentSourceDetail.raw)
		}
		s.currentSourceDetail.raw = prevRaw
		if e != nil {
			errs = append(errs, e)
			continue
		}
		result.fullEviction = result.fullEviction || pressure.fullEviction
		result.reclaimedEviction = result.reclaimedEviction || pressure.reclaimedEviction
	}
	if len(evaluated) > 0 {
		s.currentSourceDetail.raw = strings.Join(evaluated, ";")
		s.currentSourceDetail.sampleTime = now
	}
	return result, utilerrors.NewAggregate(errs)
}

// evaluateWorkloadPSI performs stage 2 (leaf attribution & anti-dilution) and
// stage 3 (sustained duration escalation) for one gated workload root:
//   - Deduplicates ancestor/descendant targets so each workload is counted once
//     via its leaf cgroup.
//   - Excludes self-limited leaves whose Δmemory.events.local.{high,max} > 0, or
//     (lazily, only when stalling) whose current/effectiveLimit meets or exceeds
//     LeafSelfLimitUsageFraction.
//   - Tolerates read/churn errors up to MaxLeafErrorFraction; higher ratios fail
//     and reset the root's state.
//   - Requires at least clamp(ceil(eligible*MinPressuredRatio), MinPods,
//     MaxRequiredPods) stalling leaves (capped at eligible) and P50 stall
//     above the leaf threshold.
//   - Escalates after 1x MemPressureDuration (reclaimed) and 3x (full).
func (s *SystemPressureEvictionPlugin) evaluateWorkloadPSI(ctx context.Context, root string, g gatedRootContext, targets []workloadPSITarget, now time.Time, cfg staticconfig.WorkloadMemoryPSIConfiguration) (systemPressureResult, error) {
	fail := func(err error) (systemPressureResult, error) {
		delete(s.workloadPSIStates, root)
		if base, ok := s.workloadPSIBaselines[root]; ok {
			base.leafBaselines = nil
			base.gateOpenAt = time.Time{}
			s.workloadPSIBaselines[root] = base
		}
		return systemPressureResult{}, err
	}
	// The trailing separator keeps a parent adjacent to all its descendants;
	// plain strings would let "-sibling" sort between them.
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].path+string(filepath.Separator) < targets[j].path+string(filepath.Separator)
	})

	base := s.workloadPSIBaselines[root]
	hadPrevLeaves := len(base.leafBaselines) > 0
	maxGap := time.Duration(syncTolerationTurns) * s.syncPeriod
	nextLeaves := make(map[string]workloadLeafBaseline, len(targets))

	var totalCandidates, leafErrors, selfLimitedCount, eligibleCount int
	pressuredSome := make([]float64, 0, len(targets))
	pressuredFull := make([]float64, 0, len(targets))

	for i, t := range targets {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		key := t.path + string(filepath.Separator)
		// The earlier entry of an adjacent ancestor/descendant pair is the
		// ancestor: skip it so one workload is counted once, via its leaf cgroup.
		if i+1 < len(targets) {
			next := targets[i+1]
			if t.path == next.path {
				return fail(fmt.Errorf("PSI root %s has shared target path %s", root, t.path))
			}
			if strings.HasPrefix(next.path+string(filepath.Separator), key) {
				continue
			}
		}
		qos, e := s.qosConf.GetQoSLevelForPod(t.pod)
		if e != nil {
			return fail(e)
		}
		if !s.supportedQosLevels.Has(qos) {
			continue
		}
		totalCandidates++
		psi, ev, inode, e := s.readTargetWorkloadLeaf(ctx, t)
		if e != nil {
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
			// High-churn pods/sandboxes may disappear or remap mid-scan.
			leafErrors++
			continue
		}
		uid := string(t.pod.UID)
		nextLeaves[uid] = workloadLeafBaseline{
			inode:       inode,
			at:          now,
			psi:         psi,
			eventsLocal: ev,
		}
		if !hadPrevLeaves {
			continue
		}
		prevLeaf, ok := base.leafBaselines[uid]
		if !ok || prevLeaf.inode == nil || !os.SameFile(prevLeaf.inode, inode) {
			continue
		}
		dt := now.Sub(prevLeaf.at)
		if dt <= 0 || dt > maxGap ||
			psi.someTotalUS < prevLeaf.psi.someTotalUS ||
			psi.fullTotalUS < prevLeaf.psi.fullTotalUS ||
			ev.high < prevLeaf.eventsLocal.high ||
			ev.max < prevLeaf.eventsLocal.max {
			continue
		}
		dtSec := dt.Seconds()
		leafSomeFrac := float64(psi.someTotalUS-prevLeaf.psi.someTotalUS) / (dtSec * 1e6)
		leafFullFrac := float64(psi.fullTotalUS-prevLeaf.psi.fullTotalUS) / (dtSec * 1e6)
		leafEventsDelta := (ev.high - prevLeaf.eventsLocal.high) + (ev.max - prevLeaf.eventsLocal.max)

		stalling := leafSomeFrac >= cfg.LeafMinSomeStallFraction || leafFullFrac >= cfg.LeafMinFullStallFraction
		selfLimited := leafEventsDelta > 0
		if !selfLimited && stalling {
			usage, usageErr := s.leafUsageReader()(t.path)
			if usageErr != nil {
				if ctx.Err() != nil {
					return fail(ctx.Err())
				}
				leafErrors++
				delete(nextLeaves, uid)
				continue
			}
			if usage.hasLimit && usage.effectiveLimit > 0 &&
				float64(usage.currentBytes) >= cfg.LeafSelfLimitUsageFraction*float64(usage.effectiveLimit) {
				selfLimited = true
			}
		}
		if selfLimited {
			selfLimitedCount++
			continue
		}
		eligibleCount++
		if stalling {
			pressuredSome = append(pressuredSome, leafSomeFrac)
			pressuredFull = append(pressuredFull, leafFullFrac)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// Recheck the root after the instance reads, not just after the root read.
	after, e := s.statCgroup(root)
	if e != nil {
		return fail(e)
	}
	if !os.SameFile(g.info, after) {
		return fail(fmt.Errorf("PSI root %s changed during sampling", root))
	}
	if totalCandidates > 0 && (leafErrors == totalCandidates || float64(leafErrors)/float64(totalCandidates) > cfg.MaxLeafErrorFraction) {
		return fail(fmt.Errorf("PSI root %s leaf error ratio too high: %d/%d", root, leafErrors, totalCandidates))
	}

	base.leafBaselines = nextLeaves
	if !hadPrevLeaves {
		base.gateOpenAt = now
		s.workloadPSIBaselines[root] = base
		delete(s.workloadPSIStates, root)
		s.currentSourceDetail.raw = fmt.Sprintf(
			"root=%s domain=%s stage=baseline root_ws=%d root_lim=%d root_avail=%d root_ev_local_d=%d root_some=%.4f root_full=%.4f leaves=%d leaf_errs=%d",
			root, g.domain, g.rootWSBytes, g.rootLimitBytes, g.rootAvailBytes, g.rootEventsLocalDelta,
			g.rootSomeFrac, g.rootFullFrac, len(nextLeaves), leafErrors)
		return systemPressureResult{}, nil
	}
	if base.gateOpenAt.IsZero() {
		base.gateOpenAt = now
	}
	s.workloadPSIBaselines[root] = base

	requiredPods := int(math.Ceil(float64(eligibleCount) * cfg.MinPressuredRatio))
	if requiredPods < cfg.MinPods {
		requiredPods = cfg.MinPods
	}
	if requiredPods > cfg.MaxRequiredPods {
		requiredPods = cfg.MaxRequiredPods
	}
	if eligibleCount > 0 && eligibleCount < requiredPods {
		requiredPods = eligibleCount
	}

	p50Some := medianFloat64(pressuredSome)
	p50Full := medianFloat64(pressuredFull)
	leafSomeThresh := float64(s.memFullThreshold) / 100.0
	leafFullThresh := float64(s.memFullThreshold) / 200.0

	if eligibleCount == 0 || len(pressuredSome) < requiredPods || (p50Some < leafSomeThresh && p50Full < leafFullThresh) {
		delete(s.workloadPSIStates, root)
		base.gateOpenAt = time.Time{}
		s.workloadPSIBaselines[root] = base
		s.currentSourceDetail.raw = fmt.Sprintf(
			"root=%s domain=%s stage=below_threshold root_ws=%d root_lim=%d root_avail=%d root_ev_local_d=%d root_some=%.4f root_full=%.4f eligible=%d self_lim=%d pressured=%d req=%d leaf_errs=%d p50_some=%.4f p50_full=%.4f",
			root, g.domain, g.rootWSBytes, g.rootLimitBytes, g.rootAvailBytes, g.rootEventsLocalDelta,
			g.rootSomeFrac, g.rootFullFrac, eligibleCount, selfLimitedCount, len(pressuredSome), requiredPods, leafErrors, p50Some, p50Full)
		return systemPressureResult{}, nil
	}

	state := s.workloadPSIStates[root]
	if state.since.IsZero() || state.some != s.memSomeThreshold || state.full != s.memFullThreshold ||
		state.duration != s.memPressureDuration || state.rootInfo == nil || !os.SameFile(state.rootInfo, g.info) ||
		now.Before(state.lastSample) || now.Sub(state.lastSample) > maxGap {
		since := now
		// Only anchor to gateOpenAt on the first confirmation after baseline capture;
		// config/inode/gap resets must restart the sustained timer from now.
		if state.since.IsZero() && !base.gateOpenAt.IsZero() && !now.Before(base.gateOpenAt) && now.Sub(base.gateOpenAt) <= maxGap {
			since = base.gateOpenAt
		}
		state = workloadPSIState{
			since:    since,
			rootInfo: g.info,
			some:     s.memSomeThreshold,
			full:     s.memFullThreshold,
			duration: s.memPressureDuration,
		}
	}
	state.lastSample = now
	s.workloadPSIStates[root] = state

	elapsed := now.Sub(state.since).Seconds()
	result := systemPressureResult{
		fullEviction:      elapsed >= 3*float64(s.memPressureDuration),
		reclaimedEviction: elapsed >= float64(s.memPressureDuration),
	}
	general.Infof("workload PSI root=%s domain=%s root_ws=%d root_lim=%d root_avail=%d root_ev_local_d=%d root_some=%.4f root_full=%.4f eligible=%d self_lim=%d pressured=%d req=%d leaf_errs=%d p50_some=%.4f p50_full=%.4f dur_s=%.1f fullEviction=%v reclaimedEviction=%v",
		root, g.domain, g.rootWSBytes, g.rootLimitBytes, g.rootAvailBytes, g.rootEventsLocalDelta,
		g.rootSomeFrac, g.rootFullFrac, eligibleCount, selfLimitedCount, len(pressuredSome), requiredPods, leafErrors, p50Some, p50Full, elapsed, result.fullEviction, result.reclaimedEviction)
	s.currentSourceDetail.raw = fmt.Sprintf(
		"root=%s domain=%s root_ws=%d root_lim=%d root_avail=%d root_ev_local_d=%d root_some=%.4f root_full=%.4f eligible=%d self_lim=%d pressured=%d req=%d leaf_errs=%d p50_some=%.4f p50_full=%.4f dur_s=%.1f",
		root, g.domain, g.rootWSBytes, g.rootLimitBytes, g.rootAvailBytes, g.rootEventsLocalDelta,
		g.rootSomeFrac, g.rootFullFrac, eligibleCount, selfLimitedCount, len(pressuredSome), requiredPods, leafErrors, p50Some, p50Full, elapsed)
	return result, nil
}

func medianFloat64(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]float64(nil), values...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}
