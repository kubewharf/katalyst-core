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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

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

// readPSIWithIdentity accepts a sample only when the same cgroup directory served
// it before and after the read: a recycled path must not inherit an old sample.
func (s *SystemPressureEvictionPlugin) readPSIWithIdentity(path string) (*common.MemoryPressure, os.FileInfo, error) {
	before, err := s.statCgroup(path)
	if err != nil {
		return nil, nil, err
	}
	return s.readPSIWithBefore(path, before)
}

func (s *SystemPressureEvictionPlugin) readPSIWithBefore(path string, before os.FileInfo) (*common.MemoryPressure, os.FileInfo, error) {
	value, err := s.readPSI(path, common.SOME)
	if err != nil {
		return nil, nil, err
	}
	if value == nil {
		return nil, nil, fmt.Errorf("PSI cgroup %s returned an empty sample", path)
	}
	after, err := s.statCgroup(path)
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(before, after) {
		return nil, nil, fmt.Errorf("PSI cgroup %s changed during read", path)
	}
	return value, after, nil
}

// readTargetPSI keeps the whole-workload binding checked around a shared sample.
func (s *SystemPressureEvictionPlugin) readTargetPSI(ctx context.Context, t workloadPSITarget) (*common.MemoryPressure, error) {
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
		return nil, err
	}
	value, _, err := s.readPSIWithIdentity(t.path)
	if err != nil {
		return nil, err
	}
	if err := checkMapping(); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *SystemPressureEvictionPlugin) detectWorkloadMemPSI(ctx context.Context) (systemPressureResult, error) {
	var result systemPressureResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !common.CheckCgroup2UnifiedMode() {
		s.workloadPSIStates = nil
		return result, nil
	}
	roots := s.workloadPaths
	// Drop timers for roots that are no longer configured: a removed root must
	// not resume an old start time when it is added back later.
	states := make(map[string]workloadPSIState, len(roots))
	for _, root := range roots {
		if state, ok := s.workloadPSIStates[root]; ok {
			states[root] = state
		}
	}
	s.workloadPSIStates = states

	high := make(map[string]os.FileInfo, len(roots))
	var maxRootAvg10 uint64
	var errs []error
	var missingRoots []string
	existingRoots := 0
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		before, e := s.statCgroup(root)
		if errors.Is(e, os.ErrNotExist) {
			delete(s.workloadPSIStates, root)
			missingRoots = append(missingRoots, root)
			continue
		}
		existingRoots++
		if e != nil {
			delete(s.workloadPSIStates, root)
			errs = append(errs, fmt.Errorf("PSI root %s: %w", root, e))
			continue
		}
		value, after, e := s.readPSIWithBefore(root, before)
		if e != nil {
			delete(s.workloadPSIStates, root)
			errs = append(errs, fmt.Errorf("PSI root %s: %w", root, e))
			continue
		}
		if value.Avg10 > maxRootAvg10 {
			maxRootAvg10 = value.Avg10
		}
		if value.Avg10 < uint64(s.memSomeThreshold) {
			delete(s.workloadPSIStates, root)
			continue
		}
		high[root] = after
	}
	if existingRoots == 0 && len(missingRoots) > 0 {
		errs = append(errs, fmt.Errorf("no configured PSI workload roots exist: %s", strings.Join(missingRoots, ", ")))
	}
	rawDetail := fmt.Sprintf("roots=%d high_roots=%d max_root_some_avg10=%d", len(roots), len(high), maxRootAvg10)
	if len(missingRoots) > 0 {
		rawDetail += fmt.Sprintf(" missing_roots=%d", len(missingRoots))
	}
	s.currentSourceDetail = systemPressureSourceDetail{
		raw: rawDetail,
		threshold: fmt.Sprintf("some=%d full=%d min_pods=%d duration_s=%d",
			s.memSomeThreshold, s.memFullThreshold, minPods, s.memPressureDuration),
		sampleTime: time.Now(),
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(high) == 0 {
		return result, utilerrors.NewAggregate(errs)
	}
	targets, e := s.psiTargets(ctx)
	if e != nil {
		// With an incomplete source, unknown members could belong to any root.
		// Conservatively discard this cycle, without erasing watermark pressure.
		for root := range high {
			delete(s.workloadPSIStates, root)
		}
		errs = append(errs, e)
		return result, utilerrors.NewAggregate(errs)
	}
	groups := make(map[string][]workloadPSITarget)
	seenUID := make(map[string]bool)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return systemPressureResult{}, err
		}
		if seenUID[string(t.pod.UID)] {
			for root := range high {
				delete(s.workloadPSIStates, root)
			}
			return result, fmt.Errorf("duplicate PSI target UID %s", t.pod.UID)
		}
		seenUID[string(t.pod.UID)] = true
		for _, root := range roots {
			if root != t.path && psiPathContains(root, t.path) {
				groups[root] = append(groups[root], t)
				break
			}
		}
	}
	now := time.Now()
	var evaluated []string
	for _, root := range roots {
		info, ok := high[root]
		if !ok {
			continue
		}
		prevRaw := s.currentSourceDetail.raw
		s.currentSourceDetail.raw = ""
		pressure, e := s.evaluateWorkloadPSI(ctx, root, info, groups[root], now)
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

func (s *SystemPressureEvictionPlugin) evaluateWorkloadPSI(ctx context.Context, root string, info os.FileInfo, targets []workloadPSITarget, now time.Time) (systemPressureResult, error) {
	fail := func(err error) (systemPressureResult, error) {
		delete(s.workloadPSIStates, root)
		return systemPressureResult{}, err
	}
	// The trailing separator keeps a parent adjacent to all its descendants;
	// plain strings would let "-sibling" sort between them.
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].path+string(filepath.Separator) < targets[j].path+string(filepath.Separator)
	})
	var total, count, pressured uint64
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
		value, e := s.readTargetPSI(ctx, t)
		if e != nil {
			return fail(fmt.Errorf("PSI target %s: %w", t.pod.UID, e))
		}
		if value.Avg10 > minMemPressure {
			pressured++
		}
		total += value.Avg10
		count++
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// Recheck the root after the instance reads, not just after the root read.
	after, e := s.statCgroup(root)
	if e != nil {
		return fail(e)
	}
	if !os.SameFile(info, after) {
		return fail(fmt.Errorf("PSI root %s changed during sampling", root))
	}
	if pressured < minPods || count == 0 || total/count < uint64(s.memFullThreshold) {
		return fail(nil)
	}
	state := s.workloadPSIStates[root]
	if state.since.IsZero() || state.some != s.memSomeThreshold || state.full != s.memFullThreshold ||
		state.duration != s.memPressureDuration || state.rootInfo == nil || !os.SameFile(state.rootInfo, info) ||
		now.Before(state.lastSample) || now.Sub(state.lastSample) > time.Duration(syncTolerationTurns)*s.syncPeriod {
		state = workloadPSIState{
			since: now, rootInfo: info,
			some: s.memSomeThreshold, full: s.memFullThreshold, duration: s.memPressureDuration,
		}
	}
	state.lastSample = now
	s.workloadPSIStates[root] = state
	elapsed := now.Sub(state.since).Seconds()
	result := systemPressureResult{
		fullEviction:      elapsed >= 3*float64(s.memPressureDuration),
		reclaimedEviction: elapsed >= float64(s.memPressureDuration),
	}
	general.Infof("workload PSI root=%s some_avg10=%d pressured=%d samples=%d duration=%.1f fullEviction=%v reclaimedEviction=%v",
		root, total/count, pressured, count, elapsed, result.fullEviction, result.reclaimedEviction)
	s.currentSourceDetail.raw = fmt.Sprintf("root=%s some_avg10=%d pressured=%d samples=%d duration_s=%.1f",
		root, total/count, pressured, count, elapsed)
	return result, nil
}
