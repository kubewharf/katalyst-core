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
	"strings"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	corepod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

type psiTargetFetcher struct {
	corepod.PodFetcherStub
	targets   []metrictypes.PodMetricTarget
	sourceErr error
	resolve   func(metrictypes.PodMetricTarget) (metrictypes.PodMetricTarget, error)
}

func (f *psiTargetFetcher) GetPodList(ctx context.Context, filter func(*v1.Pod) bool) ([]*v1.Pod, error) {
	if f.sourceErr != nil {
		return nil, f.sourceErr
	}
	pods, err := f.PodFetcherStub.GetPodList(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, target := range f.targets {
		if target.Pod != nil && (filter == nil || filter(target.Pod)) {
			pods = append(pods, target.Pod)
		}
	}
	return pods, nil
}

func (f *psiTargetFetcher) GetPodMetricTargets(context.Context) ([]metrictypes.PodMetricTarget, error) {
	return f.targets, f.sourceErr
}

func (f *psiTargetFetcher) ResolvePodMetricTarget(_ context.Context, p *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	for _, target := range f.targets {
		if target.Pod.UID == p.UID {
			if f.resolve != nil {
				x, e := f.resolve(target)
				return x, true, e
			}
			return target, true, nil
		}
	}
	return metrictypes.PodMetricTarget{}, false, nil
}

func psiPod(uid string) *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: "default", Annotations: map[string]string{apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelSharedCores}}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "first"}, {Name: "second"}}}, Status: v1.PodStatus{Phase: v1.PodRunning}}
}

// psiTestHarness simulates monotonic wall clock, host memory/reclaim counters,
// and per-cgroup v2 PSI/events/usage/stat counters for dual-domain PSI tests.
type psiTestHarness struct {
	now           time.Time
	step          time.Duration
	hostAvail     uint64
	hostTotal     uint64
	hostPgscan    uint64
	hostPgscanInc uint64
	hostErr       error

	rootReads int
	leafReads int

	rootHook func(path string, dtSec float64) (cgroupMemorySnapshot, error)
	leafHook func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error)
	useHook  func(path string) (cgroupMemoryUsage, error)

	rootCounters map[string]cgroupMemorySnapshot
	leafCounters map[string]cgroupPSISample
	leafEvents   map[string]cgroupMemoryEventsLocal
	lastRootAt   map[string]time.Time
	lastLeafAt   map[string]time.Time
}

func newPSITestHarness(p *SystemPressureEvictionPlugin) *psiTestHarness {
	h := &psiTestHarness{
		now:           time.Unix(1_700_000_000, 0),
		step:          10 * time.Second,
		hostAvail:     10 * testGiB,
		hostTotal:     1500 * testGiB,
		hostPgscanInc: 500,
		rootCounters:  map[string]cgroupMemorySnapshot{},
		leafCounters:  map[string]cgroupPSISample{},
		leafEvents:    map[string]cgroupMemoryEventsLocal{},
		lastRootAt:    map[string]time.Time{},
		lastLeafAt:    map[string]time.Time{},
	}
	p.nowFunc = func() time.Time { return h.now }
	p.readWorkloadHostMemory = func() (workloadHostMemorySample, error) {
		if h.hostErr != nil {
			return workloadHostMemorySample{}, h.hostErr
		}
		h.hostPgscan += h.hostPgscanInc
		return workloadHostMemorySample{
			at:           h.now,
			availBytes:   h.hostAvail,
			totalBytes:   h.hostTotal,
			pgscanKswapd: h.hostPgscan,
		}, nil
	}
	p.readWorkloadRoot = func(path string) (cgroupMemorySnapshot, error) {
		h.rootReads++
		dtSec := h.step.Seconds()
		if prev, ok := h.lastRootAt[path]; ok && h.now.After(prev) {
			dtSec = h.now.Sub(prev).Seconds()
		}
		h.lastRootAt[path] = h.now
		if h.rootHook != nil {
			return h.rootHook(path, dtSec)
		}
		snap := h.rootCounters[path]
		snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
		snap.psi.fullTotalUS += uint64(0.05 * dtSec * 1e6)
		snap.usage.maxBytes = math.MaxUint64
		snap.usage.highBytes = math.MaxUint64
		snap.usage.effectiveLimit = math.MaxUint64
		h.rootCounters[path] = snap
		return snap, nil
	}
	p.readWorkloadLeaf = func(path string) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
		h.leafReads++
		dtSec := h.step.Seconds()
		if prev, ok := h.lastLeafAt[path]; ok && h.now.After(prev) {
			dtSec = h.now.Sub(prev).Seconds()
		}
		h.lastLeafAt[path] = h.now
		if h.leafHook != nil {
			return h.leafHook(path, dtSec)
		}
		psi := h.leafCounters[path]
		psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
		psi.fullTotalUS += uint64(0.05 * dtSec * 1e6)
		h.leafCounters[path] = psi
		return psi, h.leafEvents[path], nil
	}
	p.readWorkloadLeafUsage = func(path string) (cgroupMemoryUsage, error) {
		if h.useHook != nil {
			return h.useHook(path)
		}
		return cgroupMemoryUsage{maxBytes: math.MaxUint64, highBytes: math.MaxUint64, effectiveLimit: math.MaxUint64}, nil
	}
	return h
}

func (h *psiTestHarness) advance() {
	h.now = h.now.Add(h.step)
}

func (h *psiTestHarness) prime(t *testing.T, p *SystemPressureEvictionPlugin) {
	t.Helper()
	// First cycle records host & root baselines; second cycle opens gate and records leaf baselines.
	for i := 0; i < 2; i++ {
		_, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		h.advance()
	}
}

func newPSITest(t *testing.T) (*SystemPressureEvictionPlugin, *psiTargetFetcher, string) {
	t.Helper()
	p, err := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	root := t.TempDir()
	p.workloadPaths = []string{root}
	p.memSomeThreshold = 15
	p.memFullThreshold = 4
	p.memPressureDuration = 15
	p.syncPeriod = 10 * time.Second
	p.workloadPSIConfig = staticconfig.DefaultWorkloadMemoryPSIConfiguration()
	f := &psiTargetFetcher{}
	p.metaServer.PodFetcher = f
	p.statCgroup = func(string) (os.FileInfo, error) { return os.Stat(root) }
	newPSITestHarness(p)
	return p, f, root
}

func newPSITestWithHarness(t *testing.T) (*SystemPressureEvictionPlugin, *psiTargetFetcher, string, *psiTestHarness) {
	t.Helper()
	p, err := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	root := t.TempDir()
	p.workloadPaths = []string{root}
	p.memSomeThreshold = 15
	p.memFullThreshold = 4
	p.memPressureDuration = 15
	p.syncPeriod = 10 * time.Second
	p.workloadPSIConfig = staticconfig.DefaultWorkloadMemoryPSIConfiguration()
	f := &psiTargetFetcher{}
	p.metaServer.PodFetcher = f
	p.statCgroup = func(string) (os.FileInfo, error) { return os.Stat(root) }
	h := newPSITestHarness(p)
	return p, f, root, h
}

func TestWorkloadPSIUsesWholeWorkloadTarget(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIUsesWholeWorkloadTarget(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIUsesWholeWorkloadTarget(t *testing.T) {
	mockey.PatchConvey("whole-workload targets participate in dual-domain PSI", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, root, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("target-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/kubepods/burstable/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(root, filepath.Base(suffix)) }).Build()
		h.prime(t, p)
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action, "workload PSI must not be lost when its UID has no kubelet-managed cgroup")
	})
}

func TestWorkloadPSIUnsupportedMode(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIUnsupportedMode(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIUnsupportedMode(t *testing.T) {
	mockey.PatchConvey("PSI detector clears stale state without reading cgroup v1", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(false).Build()
		p, _, root, h := newPSITestWithHarness(t)
		p.workloadPSIStates = map[string]workloadPSIState{root: {since: time.Now()}}
		p.workloadPSIBaselines = map[string]workloadPSIRootBaseline{root: {at: time.Now()}}
		p.workloadHostBaseline = &workloadHostMemorySample{at: time.Now()}
		result, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{}, result)
		require.Zero(t, h.rootReads)
		require.Zero(t, h.leafReads)
		require.Nil(t, p.workloadPSIStates)
		require.Nil(t, p.workloadPSIBaselines)
		require.Nil(t, p.workloadHostBaseline)
	})
}

func psiGroup(root string) []workloadPSITarget {
	result := []workloadPSITarget{}
	for i := 0; i < 3; i++ {
		p := psiPod(fmt.Sprintf("instance-%d", i))
		result = append(result, workloadPSITarget{pod: p, path: filepath.Join(root, p.Name)})
	}
	return result
}

func seedLeafBaseline(p *SystemPressureEvictionPlugin, root string, info os.FileInfo, h *psiTestHarness, group []workloadPSITarget) {
	if p.workloadPSIBaselines == nil {
		p.workloadPSIBaselines = map[string]workloadPSIRootBaseline{}
	}
	leaves := make(map[string]workloadLeafBaseline, len(group))
	for _, t := range group {
		leaves[string(t.pod.UID)] = workloadLeafBaseline{inode: info, at: h.now}
		h.lastLeafAt[t.path] = h.now
	}
	p.workloadPSIBaselines[root] = workloadPSIRootBaseline{
		rootInfo:      info,
		at:            h.now,
		gateOpenAt:    h.now,
		leafBaselines: leaves,
	}
}

func TestWorkloadPSIContinuousPressure(t *testing.T) {
	t.Parallel()
	for _, breakKind := range []string{"low", "missing", "too-few", "gap", "policy"} {
		breakKind := breakKind
		t.Run(breakKind, func(t *testing.T) {
			t.Parallel()
			p, _, root, h := newPSITestWithHarness(t)
			cfg := p.effectiveWorkloadPSIConfig()
			p.workloadPSIStates = map[string]workloadPSIState{}
			info, err := os.Stat(root)
			require.NoError(t, err)
			group := psiGroup(root)
			g := gatedRootContext{info: info, domain: workloadDomainHost}
			seedLeafBaseline(p, root, info, h, group)
			h.advance()

			action, err := p.evaluateWorkloadPSI(context.Background(), root, g, group, h.now, cfg)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{}, action)

			h.advance()
			switch breakKind {
			case "low":
				h.leafHook = func(string, float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
					return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil
				}
			case "missing":
				h.leafHook = func(string, float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
					return cgroupPSISample{}, cgroupMemoryEventsLocal{}, errors.New("read failed")
				}
			case "too-few":
				group = group[:1]
				for i := 1; i <= 3; i++ {
					idlePod := psiPod(fmt.Sprintf("idle-%d", i))
					idlePath := filepath.Join(root, idlePod.Name)
					group = append(group, workloadPSITarget{pod: idlePod, path: idlePath})
					b := p.workloadPSIBaselines[root]
					b.leafBaselines[string(idlePod.UID)] = workloadLeafBaseline{inode: info, at: h.now.Add(-h.step)}
					p.workloadPSIBaselines[root] = b
					h.lastLeafAt[idlePath] = h.now.Add(-h.step)
				}
				h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
					if strings.Contains(path, "idle-") {
						return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil
					}
					psi := h.leafCounters[path]
					psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
					h.leafCounters[path] = psi
					return psi, cgroupMemoryEventsLocal{}, nil
				}
			case "gap":
				h.now = h.now.Add(30 * time.Second)
			case "policy":
				p.memPressureDuration = 20
			}
			action, err = p.evaluateWorkloadPSI(context.Background(), root, g, group, h.now, cfg)
			if breakKind == "missing" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, systemPressureResult{}, action)

			h.leafHook = nil
			group = psiGroup(root)
			if breakKind == "missing" || breakKind == "gap" {
				// After a failure or gap, re-capture baseline before triggering.
				seedLeafBaseline(p, root, info, h, group)
			}
			h.advance()
			action, err = p.evaluateWorkloadPSI(context.Background(), root, g, group, h.now, cfg)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{}, action)
			h.now = h.now.Add(20 * time.Second)
			action, err = p.evaluateWorkloadPSI(context.Background(), root, g, group, h.now, cfg)
			require.NoError(t, err)
			require.Equal(t, systemPressureResult{reclaimedEviction: true}, action)
		})
	}
}

func TestWorkloadPSIRootTimersAreIndependent(t *testing.T) {
	t.Parallel()
	p, _, root, h := newPSITestWithHarness(t)
	cfg := p.effectiveWorkloadPSIConfig()
	p.workloadPSIStates = map[string]workloadPSIState{}
	info, err := os.Stat(root)
	require.NoError(t, err)
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	ga := gatedRootContext{info: info, domain: workloadDomainHost}
	gb := gatedRootContext{info: info, domain: workloadDomainHost}
	seedLeafBaseline(p, a, info, h, psiGroup(a))
	seedLeafBaseline(p, b, info, h, psiGroup(b))
	h.advance()
	_, err = p.evaluateWorkloadPSI(context.Background(), a, ga, psiGroup(a), h.now, cfg)
	require.NoError(t, err)
	h.advance()
	action, err := p.evaluateWorkloadPSI(context.Background(), b, gb, psiGroup(b), h.now, cfg)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{reclaimedEviction: true}, action)
	action, err = p.evaluateWorkloadPSI(context.Background(), a, ga, psiGroup(a), h.now, cfg)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{reclaimedEviction: true}, action)
}

func TestWorkloadPSINestedAndDuplicateTargets(t *testing.T) {
	t.Parallel()
	p, _, root, h := newPSITestWithHarness(t)
	cfg := p.effectiveWorkloadPSIConfig()
	p.memPressureDuration = 0
	p.workloadPSIStates = map[string]workloadPSIState{}
	info, err := os.Stat(root)
	require.NoError(t, err)
	group := psiGroup(root)
	parent := workloadPSITarget{pod: psiPod("parent"), path: root}
	sibling := workloadPSITarget{pod: psiPod("sibling"), path: root + "-sibling"}
	group = append(group, parent, sibling)
	calls := map[string]int{}
	h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
		calls[path]++
		psi := h.leafCounters[path]
		psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
		h.leafCounters[path] = psi
		return psi, cgroupMemoryEventsLocal{}, nil
	}
	seedLeafBaseline(p, root, info, h, group)
	h.advance()
	action, err := p.evaluateWorkloadPSI(context.Background(), root, gatedRootContext{info: info, domain: workloadDomainHost}, group, h.now, cfg)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
	require.Len(t, calls, 4)
	require.Zero(t, calls[root], "ancestor cgroup must not double count descendants")
	group = append(group, workloadPSITarget{pod: psiPod("duplicate"), path: group[0].path})
	_, err = p.evaluateWorkloadPSI(context.Background(), root, gatedRootContext{info: info, domain: workloadDomainHost}, group, h.now, cfg)
	require.ErrorContains(t, err, "shared target path")
}

func TestWorkloadPSIMappingAndDirectoryReplacement(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"mapping", "directory"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p, f, root, h := newPSITestWithHarness(t)
			pod := psiPod("target")
			target := metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/target", MappingRevision: 1}
			f.targets = []metrictypes.PodMetricTarget{target}
			other := t.TempDir()
			count := 0
			f.resolve = func(x metrictypes.PodMetricTarget) (metrictypes.PodMetricTarget, error) {
				count++
				if mode == "mapping" && count == 2 {
					x.MappingRevision++
				}
				return x, nil
			}
			h.leafHook = func(string, float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
				if mode == "directory" {
					p.statCgroup = func(string) (os.FileInfo, error) { return os.Stat(other) }
				}
				return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil
			}
			_, _, _, err := p.readTargetWorkloadLeaf(context.Background(), workloadPSITarget{pod: pod, path: root, target: &target})
			require.Error(t, err)
		})
	}
}

func TestWorkloadPSIPathBoundary(t *testing.T) {
	t.Parallel()
	require.True(t, psiPathContains("/root/burstable", "/root/burstable/instance"))
	require.False(t, psiPathContains("/root/burstable", "/root/burstable-other/instance"))
	require.False(t, psiPathContains("/root/burstable", "/root/burstable/../other"))
}

func TestWorkloadPSISharedAndIndependentRoots(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSISharedAndIndependentRoots(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSISharedAndIndependentRoots(t *testing.T) {
	mockey.PatchConvey("instances are grouped by actual cgroup", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		rootA, rootB := filepath.Join(base, "a"), filepath.Join(base, "b")
		p.workloadPaths = []string{rootA, rootB}
		ordinary := psiPod("ordinary")
		f.PodList = []*v1.Pod{ordinary}
		for i := 0; i < 2; i++ {
			pod := psiPod(fmt.Sprintf("workload-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/a/" + pod.Name, MappingRevision: 1})
		}
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("independent-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/b/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetPodAbsCgroupPath).To(func(string, string) (string, error) { return filepath.Join(rootA, "ordinary"), nil }).Build()
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, suffix) }).Build()
		rootCalls := map[string]int{}
		leafCalls := map[string]int{}
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			rootCalls[path]++
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			h.rootCounters[path] = snap
			return snap, nil
		}
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			leafCalls[path]++
			psi := h.leafCounters[path]
			psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			h.leafCounters[path] = psi
			return psi, cgroupMemoryEventsLocal{}, nil
		}
		h.prime(t, p)
		rootCalls = map[string]int{}
		leafCalls = map[string]int{}
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
		require.Len(t, p.workloadPSIStates, 2)
		require.Len(t, rootCalls, 2)
		require.Len(t, leafCalls, 6)
		for _, n := range leafCalls {
			require.Equal(t, 1, n)
		}
		// A failing leaf group in rootA invalidates only rootA, not rootB.
		h.advance()
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			if strings.HasPrefix(path, rootA+"/") {
				return cgroupPSISample{}, cgroupMemoryEventsLocal{}, errors.New("leaf unavailable")
			}
			psi := h.leafCounters[path]
			psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			h.leafCounters[path] = psi
			return psi, cgroupMemoryEventsLocal{}, nil
		}
		action, err = p.detectWorkloadMemPSI(context.Background())
		require.Error(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
		require.NotContains(t, p.workloadPSIStates, rootA)
		require.Contains(t, p.workloadPSIStates, rootB)
		// Unavailable inventory cannot be treated as a successful empty source.
		h.advance()
		f.sourceErr = errors.New("inventory unavailable")
		action, err = p.detectWorkloadMemPSI(context.Background())
		require.Error(t, err)
		require.Equal(t, systemPressureResult{}, action)
		require.Empty(t, p.workloadPSIStates)
	})
}

func TestWorkloadPSIKubernetesLowDoesNotGateIndependentRoot(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIKubernetesLowDoesNotGateIndependentRoot(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIKubernetesLowDoesNotGateIndependentRoot(t *testing.T) {
	mockey.PatchConvey("independent root bypasses low Kubernetes PSI", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		rootA, rootB := filepath.Join(base, "a"), filepath.Join(base, "b")
		p.workloadPaths = []string{rootA, rootB}
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("workload-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/b/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, suffix) }).Build()
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			if path != rootA {
				snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			}
			snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			h.rootCounters[path] = snap
			return snap, nil
		}
		h.prime(t, p)
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
		require.NotContains(t, p.workloadPSIStates, rootA)
		require.Contains(t, p.workloadPSIStates, rootB)
	})
}

func TestWorkloadPSIPreservesWatermarkActionOnFailure(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIPreservesWatermarkActionOnFailure(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIPreservesWatermarkActionOnFailure(t *testing.T) {
	mockey.PatchConvey("PSI failure preserves independently detected watermark pressure", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, _, _, h := newPSITestWithHarness(t)
		p.reclaimedEvictionTriggered = true
		h.rootHook = func(string, float64) (cgroupMemorySnapshot, error) {
			return cgroupMemorySnapshot{}, errors.New("PSI unavailable")
		}
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.Error(t, err)
		require.Equal(t, systemPressureResult{}, action)
		require.True(t, p.reclaimedEvictionTriggered)
		require.False(t, p.evictionTriggered)
	})
}

func TestWorkloadPSISkipsAbsentRootWhenAnotherExists(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSISkipsAbsentRootWhenAnotherExists(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSISkipsAbsentRootWhenAnotherExists(t *testing.T) {
	mockey.PatchConvey("absent workload PSI root is skipped while another root exists and resumes once created", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		rootA := filepath.Join(base, "kubepods")
		rootB := filepath.Join(base, "workloads")
		require.NoError(t, os.Mkdir(rootA, 0o755))
		p.workloadPaths = []string{rootA, rootB}
		p.workloadPSIStates = map[string]workloadPSIState{rootB: {since: h.now}}
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("pod-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/kubepods/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, suffix) }).Build()
		p.statCgroup = func(path string) (os.FileInfo, error) {
			if strings.HasPrefix(path, rootA+string(filepath.Separator)) || strings.HasPrefix(path, rootB+string(filepath.Separator)) {
				return os.Stat(rootA)
			}
			return os.Stat(path)
		}

		// rootB does not exist yet: no error, stale state cleared, rootA still triggers.
		h.prime(t, p)
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
		require.Contains(t, p.workloadPSIStates, rootA)
		require.NotContains(t, p.workloadPSIStates, rootB)

		// When rootA is idle and rootB is still missing, diagnostic reports missing_roots=1 with no error.
		h.advance()
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			if path != rootA {
				snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			}
			snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			h.rootCounters[path] = snap
			return snap, nil
		}
		action, err = p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{}, action)
		require.Contains(t, p.currentSourceDetail.raw, "missing_roots=1")

		// Once rootB appears, monitoring resumes automatically.
		require.NoError(t, os.Mkdir(rootB, 0o755))
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/workloads/" + pod.Name, MappingRevision: 1})
		}
		h.prime(t, p)
		action, err = p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, action)
		require.Contains(t, p.workloadPSIStates, rootB)
	})
}

func TestWorkloadPSIErrorsWhenAllRootsAbsent(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIErrorsWhenAllRootsAbsent(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIErrorsWhenAllRootsAbsent(t *testing.T) {
	mockey.PatchConvey("all workload PSI roots missing returns an error", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, _, base := newPSITest(t)
		rootA := filepath.Join(base, "missing-a")
		rootB := filepath.Join(base, "missing-b")
		p.workloadPaths = []string{rootA, rootB}
		p.statCgroup = func(path string) (os.FileInfo, error) {
			return os.Stat(path)
		}
		action, err := p.detectWorkloadMemPSI(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "no configured PSI workload roots exist")
		require.Equal(t, systemPressureResult{}, action)
	})
}

func TestWorkloadPSIDualDomainSelfLimitedLeafOnHealthyHost(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIDualDomainSelfLimitedLeafOnHealthyHost(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIDualDomainSelfLimitedLeafOnHealthyHost(t *testing.T) {
	mockey.PatchConvey("individual workload hitting own memory.max on healthy host never scans leaves", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, _, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		h.hostAvail = 454 * testGiB
		h.hostPgscanInc = 0
		for i := 0; i < 5; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/workloads/" + pod.Name, MappingRevision: 1})
		}
		h.prime(t, p)
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{}, res)
		require.Zero(t, h.leafReads, "O(1) pre-gate must prevent any leaf scan when both host and root-local gates are closed")
		require.Empty(t, p.workloadPSIStates)
	})
}

func TestWorkloadPSIDualDomainRootLocalLimit(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIDualDomainRootLocalLimit(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIDualDomainRootLocalLimit(t *testing.T) {
	mockey.PatchConvey("finite workload root parent limit triggers root-scoped eviction even when host RAM is abundant", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		workloadsRoot := filepath.Join(base, "workloads")
		p.workloadPaths = []string{workloadsRoot}
		p.memPressureDuration = 15
		h.hostAvail = 300 * testGiB
		h.hostPgscanInc = 0

		for i := 0; i < 4; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/workloads/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, suffix) }).Build()

		limit := uint64(1200) * testGiB
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			snap.psi.fullTotalUS += uint64(0.05 * dtSec * 1e6)
			snap.eventsLocal.high += 10
			snap.usage = cgroupMemoryUsage{
				currentBytes:   1185 * testGiB,
				maxBytes:       limit,
				highBytes:      limit,
				effectiveLimit: limit,
				hasLimit:       true,
			}
			snap.stat = cgroupMemoryStat{inactiveFile: 0, pgscan: snap.stat.pgscan + 100}
			h.rootCounters[path] = snap
			return snap, nil
		}

		// T-1 root baseline, T0 leaf baseline
		h.prime(t, p)
		// T1 (elapsed 10s < 15s) -> still warming
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{}, res)
		// T2 (elapsed 20s >= 15s) -> reclaimed
		h.advance()
		res, err = p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.True(t, res.reclaimedEviction)
		require.False(t, res.fullEviction)
		// T5 (elapsed 50s >= 45s) -> full
		for i := 0; i < 3; i++ {
			h.advance()
			res, err = p.detectWorkloadMemPSI(context.Background())
			require.NoError(t, err)
		}
		require.True(t, res.fullEviction)
		require.Contains(t, p.currentSourceDetail.raw, "domain=root_local")
	})
}

func TestWorkloadPSIRootLocalCleanInactiveFileImmunity(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIRootLocalCleanInactiveFileImmunity(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIRootLocalCleanInactiveFileImmunity(t *testing.T) {
	mockey.PatchConvey("large inactive_file keeps root workingSet below limit and gate closed", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, _, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		h.hostAvail = 300 * testGiB
		h.hostPgscanInc = 0
		for i := 0; i < 3; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/workloads/" + pod.Name, MappingRevision: 1})
		}
		limit := uint64(1200) * testGiB
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.25 * dtSec * 1e6)
			snap.eventsLocal.high += 50
			snap.usage = cgroupMemoryUsage{currentBytes: 1195 * testGiB, maxBytes: limit, highBytes: limit, effectiveLimit: limit, hasLimit: true}
			snap.stat = cgroupMemoryStat{inactiveFile: 300 * testGiB, pgscan: snap.stat.pgscan + 100}
			h.rootCounters[path] = snap
			return snap, nil
		}
		h.prime(t, p)
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{}, res)
		require.Zero(t, h.leafReads)
	})
}

func TestWorkloadPSIDenseIdlePoolAntiDilution(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIDenseIdlePoolAntiDilution(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIDenseIdlePoolAntiDilution(t *testing.T) {
	mockey.PatchConvey("500 idle workloads do not dilute 12 stalled workloads under host pressure", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		p.workloadPaths = []string{base}
		for i := 0; i < 512; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%03d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, filepath.Base(suffix)) }).Build()
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			name := filepath.Base(path)
			if name < "sbx-012" {
				psi := h.leafCounters[path]
				psi.someTotalUS += uint64(0.15 * dtSec * 1e6)
				psi.fullTotalUS += uint64(0.03 * dtSec * 1e6)
				h.leafCounters[path] = psi
				return psi, cgroupMemoryEventsLocal{}, nil
			}
			return cgroupPSISample{}, cgroupMemoryEventsLocal{}, nil
		}
		h.prime(t, p)
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, res)
		require.Contains(t, p.currentSourceDetail.raw, "req=10")
	})
}

func TestWorkloadPSISelfLimitedLeafExclusion(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSISelfLimitedLeafExclusion(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSISelfLimitedLeafExclusion(t *testing.T) {
	mockey.PatchConvey("leaves with rising events.local or >=95% usage are excluded; static historical events stay eligible", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		p.workloadPaths = []string{base}
		for i := 0; i < 4; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, filepath.Base(suffix)) }).Build()
		// sbx-0: rising events.local.max (self-limited)
		// sbx-1: high usage >= 95% effectiveLimit (self-limited)
		// sbx-2: static historical events.local.max=50 (delta=0, NOT self-limited)
		// sbx-3: normal non-self-limited leaf
		evCounts := map[string]uint64{}
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			psi := h.leafCounters[path]
			psi.someTotalUS += uint64(0.15 * dtSec * 1e6)
			h.leafCounters[path] = psi
			name := filepath.Base(path)
			switch name {
			case "sbx-0":
				evCounts[name]++
				return psi, cgroupMemoryEventsLocal{max: evCounts[name]}, nil
			case "sbx-2":
				return psi, cgroupMemoryEventsLocal{max: 50}, nil
			default:
				return psi, cgroupMemoryEventsLocal{}, nil
			}
		}
		h.useHook = func(path string) (cgroupMemoryUsage, error) {
			if filepath.Base(path) == "sbx-1" {
				return cgroupMemoryUsage{currentBytes: 96, maxBytes: 100, highBytes: math.MaxUint64, effectiveLimit: 100, hasLimit: true}, nil
			}
			return cgroupMemoryUsage{maxBytes: math.MaxUint64, highBytes: math.MaxUint64, effectiveLimit: math.MaxUint64}, nil
		}
		h.prime(t, p)
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.True(t, res.fullEviction)
		require.Contains(t, p.currentSourceDetail.raw, "eligible=2 self_lim=2 pressured=2 req=2")
	})
}

func TestWorkloadPSIFewWorkloadsAndChurnTolerance(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIFewWorkloadsAndChurnTolerance(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIFewWorkloadsAndChurnTolerance(t *testing.T) {
	mockey.PatchConvey("2 large workloads trigger root-local and <=10% churn does not reset timer", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.memPressureDuration = 0
		p.workloadPaths = []string{base}
		h.hostAvail = 300 * testGiB
		h.hostPgscanInc = 0
		for i := 0; i < 2; i++ {
			pod := psiPod(fmt.Sprintf("giant-%d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/" + pod.Name, MappingRevision: 1})
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, filepath.Base(suffix)) }).Build()
		limit := uint64(500) * testGiB
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			snap.eventsLocal.high += 10
			snap.usage = cgroupMemoryUsage{currentBytes: 495 * testGiB, maxBytes: limit, highBytes: limit, effectiveLimit: limit, hasLimit: true}
			h.rootCounters[path] = snap
			return snap, nil
		}
		h.prime(t, p)
		res, err := p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.True(t, res.fullEviction)
		require.Contains(t, p.currentSourceDetail.raw, "req=2")

		// Add 18 more workloads (total 20) and vanish 2 (10%, allowed).
		for i := 0; i < 18; i++ {
			pod := psiPod(fmt.Sprintf("sbx-%02d", i))
			f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/" + pod.Name, MappingRevision: 1})
		}
		h.prime(t, p)
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			name := filepath.Base(path)
			if name == "sbx-00" || name == "sbx-01" {
				return cgroupPSISample{}, cgroupMemoryEventsLocal{}, os.ErrNotExist
			}
			psi := h.leafCounters[path]
			psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			h.leafCounters[path] = psi
			return psi, cgroupMemoryEventsLocal{}, nil
		}
		res, err = p.detectWorkloadMemPSI(context.Background())
		require.NoError(t, err)
		require.True(t, res.fullEviction)
		require.Contains(t, p.currentSourceDetail.raw, "leaf_errs=2")

		// Vanish 3/20 (15% > 10%) -> fails root and resets state.
		h.advance()
		h.leafHook = func(path string, dtSec float64) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
			name := filepath.Base(path)
			if name == "sbx-00" || name == "sbx-01" || name == "sbx-02" {
				return cgroupPSISample{}, cgroupMemoryEventsLocal{}, os.ErrNotExist
			}
			psi := h.leafCounters[path]
			psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
			h.leafCounters[path] = psi
			return psi, cgroupMemoryEventsLocal{}, nil
		}
		res, err = p.detectWorkloadMemPSI(context.Background())
		require.ErrorContains(t, err, "leaf error ratio too high")
		require.Equal(t, systemPressureResult{}, res)
		require.NotContains(t, p.workloadPSIStates, base)
	})
}

func TestWorkloadPSICgroupV2FileReaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.pressure"), []byte(
		"some avg10=12.34 avg60=5.67 avg300=1.23 total=1234567\n"+
			"full avg10=2.34 avg60=1.00 avg300=0.50 total=234567\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events.local"), []byte(
		"low 0\nhigh 12\nmax 3\noom 1\noom_kill 0\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events"), []byte(
		"high 9999\nmax 9999\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1024\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.max"), []byte("2048\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.high"), []byte("1536\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(
		"anon 512\ninactive_file 256\npgscan 77\n",
	), 0o600))

	snap, err := readWorkloadRootSnapshot(dir)
	require.NoError(t, err)
	require.Equal(t, cgroupPSISample{someTotalUS: 1234567, fullTotalUS: 234567}, snap.psi)
	require.Equal(t, cgroupMemoryEventsLocal{high: 12, max: 3, oom: 1, oomKill: 0}, snap.eventsLocal)
	require.Equal(t, cgroupMemoryUsage{currentBytes: 1024, maxBytes: 2048, highBytes: 1536, effectiveLimit: 1536, hasLimit: true}, snap.usage)
	require.Equal(t, cgroupMemoryStat{inactiveFile: 256, pgscan: 77}, snap.stat)

	// Missing memory.events.local must fail rather than falling back to memory.events.
	require.NoError(t, os.Remove(filepath.Join(dir, "memory.events.local")))
	_, err = readCgroupMemoryEventsLocal(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWorkloadPSIRootLocalAssertsNodeTaint(t *testing.T) {
	t.Parallel()
	if *isolatedMemoryTest {
		testWorkloadPSIRootLocalAssertsNodeTaint(t)
		return
	}
	runIsolatedMemoryTest(t)
}

func testWorkloadPSIRootLocalAssertsNodeTaint(t *testing.T) {
	mockey.PatchConvey("root-local workload group asserts node MemoryPressure taint", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		p, f, base, h := newPSITestWithHarness(t)
		p.useWholePodRanking = true
		p.memPressureDuration = 0
		workloadsRoot := filepath.Join(base, "workloads")
		kubepodsRoot := filepath.Join(base, "kubepods")
		p.workloadPaths = []string{kubepodsRoot, workloadsRoot}
		h.hostAvail = 300 * testGiB
		h.hostPgscanInc = 0

		kPod := psiPod("kubepods-victim")
		sPod1 := psiPod("wl-1")
		sPod2 := psiPod("wl-2")
		sPod3 := psiPod("wl-3")
		f.targets = []metrictypes.PodMetricTarget{
			{Pod: kPod, CgroupPath: "/kubepods/" + kPod.Name, MappingRevision: 1},
			{Pod: sPod1, CgroupPath: "/workloads/" + sPod1.Name, MappingRevision: 1},
			{Pod: sPod2, CgroupPath: "/workloads/" + sPod2.Name, MappingRevision: 1},
			{Pod: sPod3, CgroupPath: "/workloads/" + sPod3.Name, MappingRevision: 1},
		}
		mockey.Mock(common.GetAbsCgroupPath).To(func(_, suffix string) string { return filepath.Join(base, suffix) }).Build()
		p.metaServer.PodFetcher = f
		limit := uint64(1200) * testGiB
		h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
			snap := h.rootCounters[path]
			if path == workloadsRoot {
				snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
				snap.eventsLocal.high += 10
				snap.usage = cgroupMemoryUsage{currentBytes: 1185 * testGiB, maxBytes: limit, highBytes: limit, effectiveLimit: limit, hasLimit: true}
			} else {
				snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
			}
			h.rootCounters[path] = snap
			return snap, nil
		}

		conf := p.dynamicConfig.GetDynamicConfiguration()
		conf.SystemEvictionPolicy = exprPtr("workload-mem-psi || system-watermark")
		conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
		conf.SystemFreeMemoryThresholdMinimum = 0
		setWatermarkTestSample(p, 100, 100, 0)

		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())
		h.advance()
		p.detectSystemPressures(context.Background())

		// Root-local workload pressure MUST assert node-level MemoryPressure taint.
		tm, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, tm.MetType)
		require.NotNil(t, tm.Condition)
		require.Equal(t, evictionConditionMemoryPressure, tm.Condition.ConditionName)
	})
}

func TestNewSamplingWorkerDeepCloneAndDisabledReset(t *testing.T) {
	t.Parallel()
	p, _, root := newPSITest(t)
	start := time.Unix(1_700_000_000, 0)
	p.kswapdStealRateExceedStartTime = &start
	p.workloadHostBaseline = &workloadHostMemorySample{at: start, availBytes: 10, totalBytes: 100}
	p.workloadPSIStates = map[string]workloadPSIState{root: {since: start}}
	p.workloadPSIBaselines = map[string]workloadPSIRootBaseline{
		root: {
			at:            start,
			leafBaselines: map[string]workloadLeafBaseline{"u1": {at: start}},
		},
	}

	worker := p.newSamplingWorker()
	*worker.kswapdStealRateExceedStartTime = start.Add(time.Hour)
	worker.workloadHostBaseline.availBytes = 99
	worker.workloadPSIStates[root] = workloadPSIState{since: start.Add(time.Hour)}
	b := worker.workloadPSIBaselines[root]
	b.leafBaselines["u2"] = workloadLeafBaseline{at: start}
	worker.workloadPSIBaselines[root] = b

	require.Equal(t, start, *p.kswapdStealRateExceedStartTime)
	require.Equal(t, uint64(10), p.workloadHostBaseline.availBytes)
	require.Equal(t, start, p.workloadPSIStates[root].since)
	require.NotContains(t, p.workloadPSIBaselines[root].leafBaselines, "u2")

	// Disabled round clears ALL sample state including baselines and kswapd timer.
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.EnableSystemLevelEviction = false
	p.detectSystemPressures(context.Background())
	require.Nil(t, p.kswapdStealRateExceedStartTime)
	require.Nil(t, p.workloadHostBaseline)
	require.Nil(t, p.workloadPSIStates)
	require.Nil(t, p.workloadPSIBaselines)
}
