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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// numaHealthzTestMu serializes parallel tests that share the global healthz
// registration key EvictionPluginNameNumaMemoryPressure.
var numaHealthzTestMu sync.Mutex

func TestNumaLifecycleDelegationAndHotDisableClearPlan(t *testing.T) {
	t.Parallel()
	numaHealthzTestMu.Lock()
	defer numaHealthzTestMu.Unlock()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	p.sampler.reader = func() []machine.NormalZoneInfo {
		return []machine.NormalZoneInfo{{Free: 100, FreeValid: true, Low: 50, LowValid: true}}
	}
	p.Start()
	defer p.Stop()
	p.Lock()
	seedNumaTestPlan(p)
	p.state.plan.decisions[0] = numaEvictionDecision{action: actionEviction, watermark: &numaWatermarkSnapshot{valid: true}}
	p.state.pressureCounts[0] = 12
	p.Unlock()
	p.SetDelegated(true)
	p.Lock()
	decisionsLen, countsLen := len(p.state.plan.decisions), len(p.state.pressureCounts)
	p.Unlock()
	require.Zero(t, decisionsLen)
	require.Zero(t, countsLen)
	require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(p.Name())].Ready)
	p.SetDelegated(false)
	p.Lock()
	seedNumaTestPlan(p)
	p.state.plan.decisions[0] = numaEvictionDecision{action: actionEviction, watermark: &numaWatermarkSnapshot{valid: true}}
	p.state.pressureCounts[0] = 12
	p.Unlock()
	cfg := makeConf().GetDynamicConfiguration()
	cfg.EnableNumaLevelEviction = false
	p.dynamicConfig.SetDynamicConfiguration(cfg)
	top, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{})
	require.NoError(t, err)
	require.Empty(t, top.TargetPods)
	p.Lock()
	gotCount := p.state.pressureCounts[0]
	p.Unlock()
	require.Equal(t, 12, gotCount, "selection does not own count resets")
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	p.Lock()
	decisionsLen, countsLen = len(p.state.plan.decisions), len(p.state.pressureCounts)
	p.Unlock()
	require.Zero(t, decisionsLen, "disabled detection clears the old round")
	require.Zero(t, countsLen)
}

func TestNumaLifecycleRestart(t *testing.T) {
	t.Parallel()
	numaHealthzTestMu.Lock()
	defer numaHealthzTestMu.Unlock()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	defer p.Stop()
	p.sampler.reader = func() []machine.NormalZoneInfo { return []machine.NormalZoneInfo{} }
	control := p.StopControl
	p.Stop()
	require.True(t, p.IsStopped())
	p.Start()
	require.Same(t, control, p.StopControl, "restart resets the existing control")
	require.False(t, p.IsStopped(), "restart must not inherit Stop-before-Start")
	require.False(t, p.StopGracePeriodExpired())
	p.Start()
	p.Stop()
	p.Stop()
	require.True(t, p.IsStopped())
	p.state.plan.decisions[0] = numaEvictionDecision{action: actionEviction, watermark: &numaWatermarkSnapshot{valid: true}}
	p.state.pressureCounts[0] = 12
	p.Start()
	require.False(t, p.IsStopped())
	require.Empty(t, p.state.plan.decisions, "restart must discard old plans")
	require.Empty(t, p.state.pressureCounts)
	p.Stop()
	_, exists := general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameNumaMemoryPressure)]
	require.False(t, exists, "Stop must unregister its heartbeat")
}

func TestNumaLifecycleStopWaitsForReadAndConcurrentRestart(t *testing.T) {
	t.Parallel()
	numaHealthzTestMu.Lock()
	t.Cleanup(numaHealthzTestMu.Unlock)
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	cfg := p.dynamicConfig.GetDynamicConfiguration()
	cfg.NumaSafeAvailableNormalSamplePeriod = time.Minute
	cfg.NumaSafeAvailableFastSamplePeriod = time.Minute
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var stopped, restarted chan struct{}
	t.Cleanup(func() {
		unblock()
		for _, done := range []chan struct{}{stopped, restarted} {
			if done == nil {
				continue
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("lifecycle transition did not finish after releasing the reader")
				return
			}
		}
		p.Stop()
	})
	var calls, active, maxActive int32
	p.sampler.reader = func() []machine.NormalZoneInfo {
		a := atomic.AddInt32(&active, 1)
		if a > atomic.LoadInt32(&maxActive) {
			atomic.StoreInt32(&maxActive, a)
		}
		defer atomic.AddInt32(&active, -1)
		if atomic.AddInt32(&calls, 1) == 1 {
			close(entered)
			<-release
		}
		infos := make([]machine.NormalZoneInfo, 0)
		for _, id := range p.metaServer.CPUDetails.NUMANodes().ToSliceNoSortInt() {
			infos = append(infos, machine.NormalZoneInfo{Node: int64(id), Free: 100, FreeValid: true, Low: 50, LowValid: true, MinValid: true})
		}
		return infos
	}
	p.Start()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sampler did not enter its first read")
	}
	p.Lock()
	oldRun := p.lifecycle.run
	p.Unlock()
	stopped = make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	select {
	case <-oldRun.ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not cancel the old run")
	}
	restarted = make(chan struct{})
	starting := make(chan struct{})
	go func() {
		close(starting)
		p.Start()
		close(restarted)
	}()
	select {
	case <-starting:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent Start did not begin")
	}
	// Cancellation proves Stop has begun waiting on this still-blocked reader.
	select {
	case <-stopped:
		t.Fatal("Stop returned while its read was still active")
	case <-restarted:
		t.Fatal("Start returned before Stop drained the old read")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	for _, done := range []chan struct{}{stopped, restarted} {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("lifecycle transition did not finish after releasing the reader")
		}
	}
	p.Lock()
	replacement := p.lifecycle.run
	p.Unlock()
	require.NotNil(t, replacement)
	require.NotSame(t, oldRun, replacement)
	require.NoError(t, replacement.ctx.Err())
	p.Start()
	require.False(t, p.IsStopped())
	require.Eventually(t, func() bool {
		p.Lock()
		defer p.Unlock()
		return p.lifecycle.run == replacement && p.sampler.latest().fresh(p.samplePeriod())
	}, 3*time.Second, time.Millisecond, "replacement run publishes a fresh sample")
	_, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(p.Name())].Ready,
		"active detector heartbeat is updated by ThresholdMet")
	p.Stop()
	require.Nil(t, p.sampler.latest(), "Stop must clear the replacement publication")
	require.EqualValues(t, 0, atomic.LoadInt32(&active))
	require.EqualValues(t, 2, atomic.LoadInt32(&calls), "exactly one read per run, including the replacement")
	require.EqualValues(t, 1, atomic.LoadInt32(&maxActive), "at most one sampling owner")
}

func TestNumaLifecycleDisabledHeartbeat(t *testing.T) {
	t.Parallel()
	numaHealthzTestMu.Lock()
	defer numaHealthzTestMu.Unlock()
	p, err := makeNumaPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.EnableNumaLevelEviction = false
	conf.NumaSafeAvailableNormalSamplePeriod = time.Millisecond
	p.dynamicConfig.SetDynamicConfiguration(conf)
	p.sampler.reader = func() []machine.NormalZoneInfo { return []machine.NormalZoneInfo{} }
	p.Start()
	defer p.Stop()
	general.UnregisterHealthCheck(EvictionPluginNameNumaMemoryPressure)
	general.RegisterHeartbeatCheck(EvictionPluginNameNumaMemoryPressure, 50*time.Millisecond, general.HealthzCheckStateNotReady, 0)
	require.Eventually(t, func() bool {
		return general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameNumaMemoryPressure)].Ready
	}, time.Second, time.Millisecond, "disabled plugin remains healthy without driver calls")
	time.Sleep(60 * time.Millisecond)
	require.True(t, general.GetRegisterReadinessCheckResult()[general.HealthzCheckName(EvictionPluginNameNumaMemoryPressure)].Ready)
}
