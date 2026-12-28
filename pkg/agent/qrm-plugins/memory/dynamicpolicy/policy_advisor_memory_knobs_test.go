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

package dynamicpolicy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/advisorsvc"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/state"
	pluginutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/asyncworker"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func memoryKnobValues(high, limit string) map[string]string {
	values := make(map[string]string)
	if high != "" {
		values[string(memoryadvisor.ControlKnobKeyMemoryHigh)] = high
	}
	if limit != "" {
		values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)] = limit
	}
	return values
}

type advisorMemoryEntryTestEmitter struct {
	metrics.DummyMetrics
	failures map[string][][]metrics.MetricTag
}

func (e *advisorMemoryEntryTestEmitter) StoreInt64(key string, _ int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if key == pluginutil.MetricNameMemoryHandleAdvisorContainerEntryFailed || key == pluginutil.MetricNameMemoryHandleAdvisorExtraEntryFailed {
		e.failures[key] = append(e.failures[key], append([]metrics.MetricTag(nil), tags...))
	}
	return nil
}

func TestAdvisorMemoryKnobsEntryFailureDoesNotAbortIndependentAdvice(t *testing.T) {
	t.Parallel()
	// Each parallel case gets its own process-global control-knob registry.
	const childKey = "KATALYST_MEMORY_ENTRY_FAILURE_TEST"
	for _, failure := range []string{"invalid value", "enqueue error", "pod entry error"} {
		failure := failure
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			if selected := os.Getenv(childKey); selected == "" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAdvisorMemoryKnobsEntryFailureDoesNotAbortIndependentAdvice$", "-test.timeout=20s")
				cmd.Env = append(os.Environ(), childKey+"="+failure)
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "isolated handler test: %s", output)
				return
			} else if selected != failure {
				return
			}
			topology, err := machine.GenerateDummyCPUTopology(16, 2, 4)
			require.NoError(t, err)
			info, err := machine.GenerateDummyMachineInfo(4, 32)
			require.NoError(t, err)
			p, err := getTestDynamicPolicyWithInitialization(topology, info, t.TempDir())
			require.NoError(t, err)
			p.metaServer = &metaserver.MetaServer{}
			emitter := &advisorMemoryEntryTestEmitter{failures: make(map[string][][]metrics.MetricTag)}
			p.emitter = emitter
			memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyMemoryLimitInBytes,
				memoryadvisor.ControlKnobHandlerWithChecker(p.handleAdvisorMemoryLimits), memoryadvisor.ControlKnobKeyMemoryHigh)
			p.cgroupOps = &cgroupOps{isCgroup2UnifiedMode: func() bool { return true }}
			queued := 0
			p.addAsyncWorkFn = func(*asyncworker.Work, asyncworker.DuplicateWorkPolicy) error {
				queued++
				return errors.New("queue unavailable")
			}
			memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyMemoryNUMAHeadroom,
				memoryadvisor.ControlKnobHandlerWithChecker(p.handleAdvisorMemoryNUMAHeadroom))
			value := "-2"
			if failure == "enqueue error" {
				value = "8192"
			}
			resp := &advisorsvc.ListAndWatchResponse{ExtraEntries: []*advisorsvc.CalculationInfo{
				{CgroupPath: "/pool", CalculationResult: &advisorsvc.CalculationResult{Values: memoryKnobValues("4096", value)}},
				{CalculationResult: &advisorsvc.CalculationResult{Values: map[string]string{string(memoryadvisor.ControlKnobKeyMemoryNUMAHeadroom): `{"0":1234}`}}},
			}}
			if failure == "pod entry error" {
				resp.PodEntries = map[string]*advisorsvc.CalculationEntries{"pod": {ContainerEntries: map[string]*advisorsvc.CalculationInfo{"main": resp.ExtraEntries[0]}}}
				resp.ExtraEntries = resp.ExtraEntries[1:]
			}
			require.Error(t, p.handleAdvisorResp(resp, nil), "entry error must remain observable")
			failureMetric, otherMetric := pluginutil.MetricNameMemoryHandleAdvisorExtraEntryFailed, pluginutil.MetricNameMemoryHandleAdvisorContainerEntryFailed
			wantTags := metrics.ConvertMapToTags(map[string]string{"cgroupPath": "/pool"})
			if failure == "pod entry error" {
				failureMetric, otherMetric = otherMetric, failureMetric
				wantTags = metrics.ConvertMapToTags(map[string]string{"entryName": "pod", "subEntryName": "main"})
			}
			require.Len(t, emitter.failures[failureMetric], 1, "shared handler failure is counted once")
			require.ElementsMatch(t, wantTags, emitter.failures[failureMetric][0])
			require.Empty(t, emitter.failures[otherMetric])
			require.Equal(t, int64(1234), p.state.GetNUMAHeadroom()[0], "later independent advice still applies")
			require.Empty(t, p.advisorMemoryKnobs, "failed enqueue must not leave pending state")
			if failure == "enqueue error" {
				require.Equal(t, 1, queued, "high/max are attempted only once even on failure")
			} else {
				require.Zero(t, queued)
			}
		})
	}
}

func TestAdvisorMemoryLimitsRegisteredEntry(t *testing.T) {
	t.Parallel()
	const childKey = "KATALYST_MEMORY_LIMITS_ENTRY_TEST"
	if os.Getenv(childKey) == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAdvisorMemoryLimitsRegisteredEntry$", "-test.timeout=20s")
		cmd.Env = append(os.Environ(), childKey+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "isolated handler test: %s", output)
		return
	}
	topology, err := machine.GenerateDummyCPUTopology(16, 2, 4)
	require.NoError(t, err)
	info, err := machine.GenerateDummyMachineInfo(4, 32)
	require.NoError(t, err)
	p, err := getTestDynamicPolicyWithInitialization(topology, info, t.TempDir())
	require.NoError(t, err)
	p.metaServer = &metaserver.MetaServer{}
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyMemoryLimitInBytes,
		memoryadvisor.ControlKnobHandlerWithChecker(p.handleAdvisorMemoryLimits), memoryadvisor.ControlKnobKeyMemoryHigh)
	var works []*asyncworker.Work
	var writes []string
	p.cgroupOps = &cgroupOps{
		isCgroup2UnifiedMode: func() bool { return true },
		writeMemoryKnob: func(rel, file, value string) error {
			writes = append(writes, rel+":"+file+"="+value)
			return nil
		},
	}
	p.addAsyncWorkFn = func(work *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error {
		works = append(works, work)
		return nil
	}
	resp := &advisorsvc.ListAndWatchResponse{ExtraEntries: []*advisorsvc.CalculationInfo{
		{CgroupPath: "/pair", CalculationResult: &advisorsvc.CalculationResult{Values: memoryKnobValues("4096", "8192")}},
		{CgroupPath: "/high", CalculationResult: &advisorsvc.CalculationResult{Values: memoryKnobValues("2048", "")}},
		{CgroupPath: "/limit", CalculationResult: &advisorsvc.CalculationResult{Values: memoryKnobValues("", "16384")}},
	}}
	require.NoError(t, p.handleAdvisorResp(resp, nil))
	require.Len(t, works, 3, "one enqueue per entry, including single-key advice")
	require.Empty(t, writes, "physical writes must not run in the response loop")
	for _, work := range works {
		require.NoError(t, work.Fn.(func(context.Context) error)(context.Background()))
	}
	require.Equal(t, []string{
		"/pair:memory.high=4096", "/pair:memory.max=8192",
		"/high:memory.high=2048", "/limit:memory.max=16384",
	}, writes)
}

func TestAdvisorMemoryKnobsMergePendingAndRollbackEnqueue(t *testing.T) {
	t.Parallel()
	var works []*asyncworker.Work
	p := &DynamicPolicy{stopCh: make(chan struct{}), cgroupOps: &cgroupOps{isCgroup2UnifiedMode: func() bool { return true }}}
	p.addAsyncWorkFn = func(w *asyncworker.Work, policy asyncworker.DuplicateWorkPolicy) error {
		require.Equal(t, asyncworker.DuplicateWorkPolicy(asyncworker.DuplicateWorkPolicyOverride), policy)
		works = append(works, w)
		return nil
	}
	require.NoError(t, p.queueAdvisorMemoryKnobs("/kubepods//pool", memoryKnobValues("4096", "8192"), metrics.DummyMetrics{}))
	first := p.advisorMemoryKnobs["/kubepods/pool"]
	require.NoError(t, p.queueAdvisorMemoryKnobs("kubepods/pool", memoryKnobValues("", "16384"), metrics.DummyMetrics{}))
	require.Equal(t, works[0].Name, works[1].Name)
	require.Equal(t, "4096", first.high, "queued snapshots are immutable")
	require.Equal(t, "8192", first.limit)
	require.Equal(t, &advisorMemoryKnobs{high: "4096", limit: "16384"}, p.advisorMemoryKnobs["/kubepods/pool"])
	before := p.advisorMemoryKnobs["/kubepods/pool"]
	p.addAsyncWorkFn = func(*asyncworker.Work, asyncworker.DuplicateWorkPolicy) error { return errors.New("queue unavailable") }
	require.Error(t, p.queueAdvisorMemoryKnobs("/kubepods/pool", memoryKnobValues("2048", ""), metrics.DummyMetrics{}))
	require.Same(t, before, p.advisorMemoryKnobs["/kubepods/pool"])
	require.Error(t, p.queueAdvisorMemoryKnobs("/kubepods/../pool", memoryKnobValues("2048", ""), metrics.DummyMetrics{}))
}

func TestAdvisorMemoryKnobsSerialLatestAndNoPolicyLock(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	var once sync.Once
	defer once.Do(func() { close(release) })
	var lock sync.Mutex
	var writes []string
	workers := asyncworker.NewAsyncLimitedWorkers("test-memory-knobs", 2, metrics.DummyMetrics{})
	p := &DynamicPolicy{
		stopCh:                 stop,
		asyncLimitedWorkersMap: map[string]*asyncworker.AsyncLimitedWorkers{memoryPluginAsyncWorkTopicMemoryKnobs: workers},
		cgroupOps: &cgroupOps{
			isCgroup2UnifiedMode: func() bool { return true },
			writeMemoryKnob: func(_ string, file, value string) error {
				lock.Lock()
				writes = append(writes, file+"="+value)
				lock.Unlock()
				if file == "memory.high" && value == "4096" {
					close(entered)
					<-release
				}
				if file == "memory.max" && value == "32768" {
					close(finished)
				}
				return nil
			},
		},
	}
	require.NoError(t, workers.Start(stop))
	// This is the actual caller contract: enqueue while the policy lock is held.
	p.Lock()
	err := p.queueAdvisorMemoryKnobs("/kubepods/pool", memoryKnobValues("4096", "8192"), metrics.DummyMetrics{})
	p.Unlock()
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first write did not start")
	}
	policyLockAcquired := make(chan struct{})
	go func() { p.Lock(); close(policyLockAcquired); p.Unlock() }()
	select {
	case <-policyLockAcquired:
	case <-time.After(5 * time.Second):
		t.Fatal("physical write holds policy lock")
	}
	require.NoError(t, p.queueAdvisorMemoryKnobs("/kubepods/pool", memoryKnobValues("8192", "16384"), metrics.DummyMetrics{}))
	require.NoError(t, p.queueAdvisorMemoryKnobs("/kubepods/pool", memoryKnobValues("16384", "32768"), metrics.DummyMetrics{}))
	lock.Lock()
	require.Equal(t, []string{"memory.high=4096"}, writes, "new write must not overtake blocked syscall")
	lock.Unlock()
	once.Do(func() { close(release) })
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("latest pending work did not finish")
	}
	lock.Lock()
	require.Equal(t, []string{"memory.high=4096", "memory.high=16384", "memory.max=32768"}, writes)
	lock.Unlock()
}

func TestAdvisorMemoryKnobsNewLifecycleRequeuesIdenticalTarget(t *testing.T) {
	t.Parallel()
	var works []*asyncworker.Work
	var writes []string
	oldStop := make(chan struct{})
	p := &DynamicPolicy{stopCh: oldStop, cgroupOps: &cgroupOps{
		isCgroup2UnifiedMode: func() bool { return true },
		writeMemoryKnob: func(_ string, file, value string) error {
			writes = append(writes, file+"="+value)
			return nil
		},
	}}
	p.addAsyncWorkFn = func(w *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error {
		works = append(works, w)
		return nil
	}
	require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("4096", "8192"), metrics.DummyMetrics{}))
	// Stop closes the old channel; Start installs a new channel on this same policy.
	close(oldStop)
	p.stopCh = make(chan struct{})
	require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("4096", "8192"), metrics.DummyMetrics{}))
	require.Len(t, works, 2, "old-lifecycle deduplication must not swallow the new target")
	newTarget := p.advisorMemoryKnobs["/pool"]
	require.ErrorIs(t, works[0].Fn.(func(context.Context) error)(context.Background()), context.Canceled)
	require.Same(t, newTarget, p.advisorMemoryKnobs["/pool"], "old completion must not remove new pending work")
	require.Empty(t, writes)
	require.NoError(t, works[1].Fn.(func(context.Context) error)(context.Background()))
	require.Equal(t, []string{"memory.high=4096", "memory.max=8192"}, writes)
	require.Empty(t, p.advisorMemoryKnobs)
}

func TestAdvisorMemoryKnobsCompletionCleanup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		panic bool
	}{
		{name: "write error"}, {name: "write panic", panic: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var work *asyncworker.Work
			p := &DynamicPolicy{stopCh: make(chan struct{}), cgroupOps: &cgroupOps{
				isCgroup2UnifiedMode: func() bool { return true },
				writeMemoryKnob: func(string, string, string) error {
					if tc.panic {
						panic("write failed")
					}
					return errors.New("write failed")
				},
			}}
			p.addAsyncWorkFn = func(w *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error { work = w; return nil }
			require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("4096", "8192"), metrics.DummyMetrics{}))
			fn := work.Fn.(func(context.Context) error)
			if tc.panic {
				require.Panics(t, func() { _ = fn(context.Background()) })
			} else {
				require.Error(t, fn(context.Background()))
			}
			require.Empty(t, p.advisorMemoryKnobs, "completed failures must permit a later fresh retry")
		})
	}
}

type memoryKnobFailureEmitter struct {
	metrics.DummyMetrics
	keys []string
	vals []int64
	tags [][]metrics.MetricTag
}

func (e *memoryKnobFailureEmitter) StoreInt64(key string, val int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	e.keys = append(e.keys, key)
	e.vals = append(e.vals, val)
	e.tags = append(e.tags, append([]metrics.MetricTag(nil), tags...))
	return nil
}

func TestAdvisorMemoryKnobsPhysicalFailureMetric(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		container     bool
		cancel        bool
		physicalError bool
	}{
		{name: "extra write failure", physicalError: true},
		{name: "container write failure", container: true, physicalError: true},
		{name: "canceled before write", cancel: true},
		{name: "physical failure after cancellation", cancel: true, physicalError: true},
		{name: "successful write"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := &DynamicPolicy{stopCh: make(chan struct{}), cgroupOps: &cgroupOps{
				isCgroup2UnifiedMode: func() bool { return true },
				writeMemoryKnob: func(string, string, string) error {
					if tc.cancel {
						cancel()
					}
					if tc.physicalError {
						return errors.New("EPERM")
					}
					return nil
				},
			}}
			var work *asyncworker.Work
			p.addAsyncWorkFn = func(w *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error { work = w; return nil }
			emitter := &memoryKnobFailureEmitter{}
			var tags []metrics.MetricTag
			wantMetric := pluginutil.MetricNameMemoryHandleAdvisorExtraEntryFailed
			if tc.container {
				tags = metrics.ConvertMapToTags(map[string]string{"entryName": "pod", "subEntryName": "main"})
				wantMetric = pluginutil.MetricNameMemoryHandleAdvisorContainerEntryFailed
			}
			require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("4096", "8192"), emitter, tags...))
			if len(tags) > 0 {
				tags[0].Val = "changed"
			}
			if tc.cancel && !tc.physicalError {
				cancel()
			}
			err := work.Fn.(func(context.Context) error)(ctx)
			if tc.physicalError {
				require.ErrorContains(t, err, "EPERM")
				require.Equal(t, []string{wantMetric}, emitter.keys)
				wantTags := map[string]string{"cgroupPath": "/pool"}
				if tc.container {
					wantTags = map[string]string{"entryName": "pod", "subEntryName": "main"}
				}
				require.ElementsMatch(t, metrics.ConvertMapToTags(wantTags), emitter.tags[0])
			} else if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, emitter.keys)
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{pluginutil.MetricNameMemoryHandleAdvisorMemoryHigh, pluginutil.MetricNameMemoryHandleAdvisorMemoryLimit}, emitter.keys)
			}
			require.Empty(t, p.advisorMemoryKnobs)
		})
	}
}

func TestAdvisorMemoryKnobsFailureIsolationAndContinuationFence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                                                                     string
		highFailure, maxFailure, replace, statFailure, cancel, stop, cancelInStat, terminalWrite bool
	}{
		{name: "high failure", highFailure: true},
		{name: "both failures", highFailure: true, maxFailure: true},
		{name: "replacement after success", replace: true},
		{name: "replacement after failure", replace: true, highFailure: true},
		{name: "stat failure", statFailure: true, highFailure: true},
		{name: "cancel after failure", cancel: true, highFailure: true},
		{name: "stop after failure", stop: true, highFailure: true},
		{name: "cancel in identity read", cancelInStat: true, highFailure: true},
		{name: "identity error in write", terminalWrite: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original, err := os.Stat(t.TempDir())
			require.NoError(t, err)
			replacement, err := os.Stat(t.TempDir())
			require.NoError(t, err)
			highCause, maxCause, statCause := errors.New("high readback failed"), errors.New("max write failed"), errors.New("identity read failed")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopCh := make(chan struct{})
			var writes []string
			stats := 0
			p := &DynamicPolicy{stopCh: stopCh, cgroupOps: &cgroupOps{
				isCgroup2UnifiedMode: func() bool { return true },
				statMemoryCgroup: func(string) (os.FileInfo, error) {
					stats++
					if stats == 2 {
						if tc.cancelInStat {
							cancel()
						}
						if tc.statFailure {
							return nil, statCause
						}
						if tc.replace {
							return replacement, nil
						}
					}
					return original, nil
				},
				writeMemoryKnob: func(_ string, file, value string) error {
					writes = append(writes, file+"="+value)
					if file == "memory.high" {
						if tc.terminalWrite {
							return errAdvisorMemoryCgroupIdentityChanged
						}
						if tc.cancel {
							cancel()
						}
						if tc.stop {
							close(stopCh)
						}
						if tc.highFailure {
							return highCause
						}
					} else if tc.maxFailure {
						return maxCause
					}
					return nil
				},
			}}
			var work *asyncworker.Work
			p.addAsyncWorkFn = func(w *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error { work = w; return nil }
			emitter := &memoryKnobFailureEmitter{}
			require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("4096", "8192"), emitter))
			err = work.Fn.(func(context.Context) error)(ctx)
			if tc.highFailure {
				require.ErrorIs(t, err, highCause)
			}
			if tc.maxFailure {
				require.ErrorIs(t, err, maxCause)
			}
			if tc.replace || tc.terminalWrite {
				require.ErrorIs(t, err, errAdvisorMemoryCgroupIdentityChanged)
			}
			if tc.statFailure {
				require.ErrorIs(t, err, statCause)
			}
			if tc.cancel || tc.stop || tc.cancelInStat {
				require.ErrorIs(t, err, context.Canceled)
			}
			wantWrites := []string{"memory.high=4096"}
			if !tc.replace && !tc.statFailure && !tc.cancel && !tc.stop && !tc.cancelInStat && !tc.terminalWrite {
				wantWrites = append(wantWrites, "memory.max=8192")
			}
			require.Equal(t, wantWrites, writes)
			require.Contains(t, emitter.keys, pluginutil.MetricNameMemoryHandleAdvisorExtraEntryFailed, "physical failure survives later cancellation")
			require.Empty(t, p.advisorMemoryKnobs)
		})
	}
}

func TestAdvisorMemoryKnobsErrorCancelAndSentinels(t *testing.T) {
	t.Parallel()
	p := &DynamicPolicy{stopCh: make(chan struct{}), cgroupOps: &cgroupOps{isCgroup2UnifiedMode: func() bool { return true }}}
	var writes []string
	p.cgroupOps.writeMemoryKnob = func(_ string, file, value string) error {
		writes = append(writes, file+"="+value)
		return errors.New("readback failed")
	}
	err := p.applyAdvisorMemoryKnobs(context.Background(), p.stopCh, "/pool", &advisorMemoryKnobs{high: "4096", limit: "8192"}, metrics.DummyMetrics{})
	require.ErrorContains(t, err, "readback failed")
	require.Equal(t, []string{"memory.high=4096", "memory.max=8192"}, writes)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, p.applyAdvisorMemoryKnobs(ctx, p.stopCh, "/pool", &advisorMemoryKnobs{limit: "8192"}, metrics.DummyMetrics{}), context.Canceled)
	p.addAsyncWorkFn = func(*asyncworker.Work, asyncworker.DuplicateWorkPolicy) error { return nil }
	require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("0", ""), metrics.DummyMetrics{}))
	require.Empty(t, p.advisorMemoryKnobs)
	require.NoError(t, p.queueAdvisorMemoryKnobs("/pool", memoryKnobValues("-1", "-1"), metrics.DummyMetrics{}))
	require.Equal(t, &advisorMemoryKnobs{high: "max", limit: "max"}, p.advisorMemoryKnobs["/pool"])
	p.cgroupOps.isCgroup2UnifiedMode = func() bool { return false }
	require.NoError(t, p.queueAdvisorMemoryKnobs("/v1-unlimited", memoryKnobValues("", "-1"), metrics.DummyMetrics{}))
	require.Equal(t, &advisorMemoryKnobs{limit: "-1"}, p.advisorMemoryKnobs["/v1-unlimited"])
	v1Emitter := &memoryKnobFailureEmitter{}
	var v1Writes []string
	p.cgroupOps.writeMemoryKnob = func(_ string, file, value string) error {
		v1Writes = append(v1Writes, file+"="+value)
		return nil
	}
	require.NoError(t, p.applyAdvisorMemoryKnobs(context.Background(), p.stopCh, "/v1-unlimited", &advisorMemoryKnobs{limit: "-1"}, v1Emitter))
	require.Equal(t, []string{"memory.limit_in_bytes=-1"}, v1Writes)
	require.Equal(t, []string{pluginutil.MetricNameMemoryHandleAdvisorMemoryLimit}, v1Emitter.keys)
	require.Equal(t, []int64{-1}, v1Emitter.vals)
	require.NoError(t, p.queueAdvisorMemoryKnobs("/v1", memoryKnobValues("4096", "0"), metrics.DummyMetrics{}))
	require.Equal(t, &advisorMemoryKnobs{limit: "0"}, p.advisorMemoryKnobs["/v1"])
}

func TestAdvisorMemoryKnobsIgnoreNotExistFailureMetric(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		container   bool
		statErr     error
		highErr     error
		limitErr    error
		wantFailure bool
	}{
		{name: "extra stat ENOENT", statErr: os.ErrNotExist},
		{name: "extra write ENOENT", highErr: os.ErrNotExist},
		{name: "container stat ENOENT", container: true, statErr: os.ErrNotExist},
		{name: "container write ENOENT", container: true, highErr: os.ErrNotExist},
		{name: "mixed EPERM and ENOENT still emits failure", highErr: errors.New("EPERM"), limitErr: os.ErrNotExist, wantFailure: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original, err := os.Stat(t.TempDir())
			require.NoError(t, err)
			p := &DynamicPolicy{stopCh: make(chan struct{}), cgroupOps: &cgroupOps{
				isCgroup2UnifiedMode: func() bool { return true },
				statMemoryCgroup: func(string) (os.FileInfo, error) {
					if tc.statErr != nil {
						return nil, tc.statErr
					}
					return original, nil
				},
				writeMemoryKnob: func(_ string, file, _ string) error {
					if file == "memory.high" {
						return tc.highErr
					}
					return tc.limitErr
				},
			}}
			var work *asyncworker.Work
			p.addAsyncWorkFn = func(w *asyncworker.Work, _ asyncworker.DuplicateWorkPolicy) error { work = w; return nil }
			emitter := &memoryKnobFailureEmitter{}
			var tags []metrics.MetricTag
			wantMetric := pluginutil.MetricNameMemoryHandleAdvisorExtraEntryFailed
			if tc.container {
				tags = metrics.ConvertMapToTags(map[string]string{"entryName": "pod", "subEntryName": "main"})
				wantMetric = pluginutil.MetricNameMemoryHandleAdvisorContainerEntryFailed
			}
			require.NoError(t, p.queueAdvisorMemoryKnobs("/sandboxes", memoryKnobValues("4096", "8192"), emitter, tags...))
			err = work.Fn.(func(context.Context) error)(context.Background())
			require.ErrorIs(t, err, os.ErrNotExist)
			if tc.wantFailure {
				require.ErrorContains(t, err, "EPERM")
				require.Equal(t, []string{wantMetric}, emitter.keys)
			} else {
				require.Empty(t, emitter.keys)
			}
			require.Empty(t, p.advisorMemoryKnobs)
		})
	}
}

// Both scalar wire keys use one handler. Without a cgroup path high remains a
// no-op and an independent valid hard limit must still update OCI state.
func TestAdvisorMemoryLimitsOCIFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, high, limit, wantLimit string
		wantError                    bool
	}{
		{"pair", "4096", "8192", "8192", false},
		{"high only", "4096", "", "1024", false},
		{"limit only", "", "0", "0", false},
		{"unlimited", "", "-1", "-1", false},
		{"invalid high keeps limit", "invalid", "8192", "8192", true},
		{"invalid limit keeps state", "4096", "invalid", "1024", true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &DynamicPolicy{}
			allocation := &state.AllocationInfo{ExtraControlKnobInfo: map[string]commonstate.ControlKnobInfo{
				string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes): {ControlKnobValue: "1024", OciPropertyName: pluginutil.OCIPropertyNameMemoryLimitInBytes},
			}}
			entries := state.PodResourceEntries{v1.ResourceMemory: {"pod": {"main": allocation}}}
			info := &advisorsvc.CalculationInfo{CalculationResult: &advisorsvc.CalculationResult{Values: memoryKnobValues(tc.high, tc.limit)}}
			err := p.handleAdvisorMemoryLimits(nil, nil, nil, metrics.DummyMetrics{}, nil, "pod", "main", info, entries)
			require.Equal(t, tc.wantError, err != nil)
			require.Equal(t, commonstate.ControlKnobInfo{ControlKnobValue: tc.wantLimit, OciPropertyName: pluginutil.OCIPropertyNameMemoryLimitInBytes},
				allocation.ExtraControlKnobInfo[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
		})
	}
}
