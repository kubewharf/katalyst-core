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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func TestSystemPressureDetectorLifecycleExtension(t *testing.T) {
	t.Parallel()
	// A new source must get the same lifecycle rules without being named in
	// the coordinator or depending on either built-in stateful detector.
	const source = "additional-pressure-source"
	for _, tt := range []struct {
		name                    string
		oldEnabled, nextEnabled bool
		oldReferenced           bool
		nextReferenced          bool
		configChanged           bool
		wantReset               bool
	}{
		{name: "continuous", oldEnabled: true, nextEnabled: true, oldReferenced: true, nextReferenced: true},
		{name: "removed", oldEnabled: true, nextEnabled: true, oldReferenced: true, wantReset: true},
		{name: "added", oldEnabled: true, nextEnabled: true, nextReferenced: true, wantReset: true},
		{name: "disabled", oldEnabled: true, oldReferenced: true, wantReset: true},
		{name: "enabled", nextEnabled: true, nextReferenced: true, wantReset: true},
		{name: "parameters changed", oldEnabled: true, nextEnabled: true, oldReferenced: true, nextReferenced: true, configChanged: true, wantReset: true},
		{name: "unreferenced parameters changed", oldEnabled: true, nextEnabled: true, configChanged: true, wantReset: true},
		{name: "unreferenced unchanged", oldEnabled: true, nextEnabled: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			old, next := dynamic.NewConfiguration(), dynamic.NewConfiguration()
			old.EnableSystemLevelEviction, next.EnableSystemLevelEviction = tt.oldEnabled, tt.nextEnabled
			oldSources, nextSources := sets.NewString(), sets.NewString()
			if tt.oldReferenced {
				oldSources.Insert(source)
			}
			if tt.nextReferenced {
				nextSources.Insert(source)
			}
			p := &SystemPressureEvictionPlugin{}
			resets := 0
			detector := systemPressureDetector{
				source: source,
				reset: func(got *SystemPressureEvictionPlugin) {
					require.Same(t, p, got)
					resets++
				},
				configChanged: func(*dynamic.Configuration, *dynamic.Configuration) bool { return tt.configChanged },
			}
			detector.invalidate(p, old, next, oldSources, nextSources)
			if tt.wantReset {
				require.Equal(t, 1, resets)
			} else {
				require.Zero(t, resets)
			}
		})
	}
}

func TestSystemPressureDetectorOwnsDecision(t *testing.T) {
	t.Parallel()
	p := &SystemPressureEvictionPlugin{}
	conf := dynamic.NewConfiguration()
	samples, checks := 0, 0
	valid := true
	detector := systemPressureDetector{
		source: "additional-pressure-source",
		sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
			samples++
			return systemPressureResult{fullEviction: true, reclaimedEviction: true}, nil
		},
		valid: func(*SystemPressureEvictionPlugin, *dynamic.Configuration, time.Time, *pressureForecast) bool {
			checks++
			return valid
		},
	}
	result, err := detector.collect(context.Background(), p, conf)
	require.NoError(t, err)
	require.True(t, result.fullEviction)
	require.False(t, detector.revalidate(p, conf, time.Now()))
	require.Equal(t, result, detector.result)
	valid = false
	require.True(t, detector.revalidate(p, conf, time.Now()))
	require.Equal(t, systemPressureResult{}, detector.result)
	require.False(t, detector.revalidate(p, conf, time.Now()), "a revoked decision cannot be revived without sampling")
	require.Equal(t, 1, samples, "consumption does not sample again")
	require.Equal(t, 2, checks)
	valid = true
	_, err = detector.collect(context.Background(), p, conf)
	require.NoError(t, err)
	require.True(t, detector.result.fullEviction)
	require.Equal(t, 2, samples)
	detector.invalidate(p, conf, conf, sets.NewString(detector.source), sets.NewString(detector.source))
	require.Equal(t, systemPressureResult{}, detector.result, "configuration invalidation clears even stateless decisions")
}

func TestSystemPressureDetectorRevalidationPreservesPolicy(t *testing.T) {
	t.Parallel()
	for _, op := range []string{" || ", " && "} {
		op := op
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			p, err := makeSystemPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.EnableSystemLevelEviction = true
			conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			conf.SystemEvictionPolicy = exprPtr("system-watermark" + op + "workload-mem-psi")
			valid, samples := true, 0
			p.detectors = []systemPressureDetector{
				{
					source: "system-watermark",
					sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
						samples++
						return systemPressureResult{fullEviction: true}, nil
					},
					valid: func(*SystemPressureEvictionPlugin, *dynamic.Configuration, time.Time, *pressureForecast) bool {
						return valid
					},
				},
				{
					source: "workload-mem-psi",
					sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
						samples++
						return systemPressureResult{fullEviction: true}, nil
					},
				},
			}
			p.detectSystemPressures(context.Background())
			require.True(t, p.evictionTriggered)
			generation, sampledAt := p.detectionGeneration, p.detectionTime
			valid = false
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, op == " || ", resp.MetType != 0)
			require.Equal(t, generation+1, p.detectionGeneration)
			require.Equal(t, sampledAt, p.detectionTime)
			require.Equal(t, 2, samples)
			valid = true
			_, err = p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.False(t, p.detectors[0].result.fullEviction, "revoked pressure waits for a new detection round")
			require.Equal(t, generation+1, p.detectionGeneration)
			p.detectSystemPressures(context.Background())
			require.True(t, p.evictionTriggered)
			require.Equal(t, 4, samples)
			p.detectionTime = time.Now().Add(-4 * p.syncPeriod)
			require.False(t, p.detectionIsFresh(), "source validation cannot extend the detection round")
		})
	}
}

func TestSystemPressureDetectorStateBelongsToPlugin(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	other, otherMF := kubeletTestPlugin()
	// Even copying detector descriptors must not alias kubelet observations.
	other.detectors = append([]systemPressureDetector(nil), p.detectors...)
	first, second := kubeletTestSnapshot(), kubeletTestSnapshot()
	second.AvailableBytes = 5
	mf.SetByStringIndex("kubelet.memory.pressure.snapshot", first)
	otherMF.SetByStringIndex("kubelet.memory.pressure.snapshot", second)
	_, err := p.detectors[0].collect(context.Background(), p, p.dynamicConfig.GetDynamicConfiguration())
	require.NoError(t, err)
	decision := p.kubeletDecision
	_, err = other.detectors[0].collect(context.Background(), other, other.dynamicConfig.GetDynamicConfiguration())
	require.NoError(t, err)
	require.Same(t, decision, p.kubeletDecision)
	require.NotSame(t, p.kubeletDecision, other.kubeletDecision)
	require.True(t, p.detectors[0].valid(p, p.dynamicConfig.GetDynamicConfiguration(), time.Now(), &pressureForecast{}))
	other.detectors[0].reset(other)
	require.Nil(t, other.kubeletDecision)
	require.Same(t, decision, p.kubeletDecision)
}

func TestSystemPressureDetectorConstructorInitialization(t *testing.T) {
	t.Parallel()
	p, err := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	require.Len(t, p.detectors, len(systemPressureDetectors()))
	require.Nil(t, p.kubeletDecision)
	for _, detector := range p.detectors {
		require.NotNil(t, detector.sample)
		require.False(t, detector.sampled)
	}
}

func TestSystemPressureDetectorsCoverPolicySources(t *testing.T) {
	t.Parallel()
	expr, err := evictionconfig.ParseSystemEvictionPolicy("kubelet-allocatable-memory || system-kswapd-steal || system-watermark || workload-mem-psi || host-memory-psi")
	require.NoError(t, err)
	var sources []string
	for _, detector := range systemPressureDetectors() {
		require.NotNil(t, detector.sample, detector.source)
		require.NotContains(t, sources, detector.source)
		sources = append(sources, detector.source)
	}
	require.Equal(t, expr.Sources(), sources, "keep the existing sorted sampling order")
}

func TestSystemPressureDetectorInitialAndStatelessInvalidation(t *testing.T) {
	t.Parallel()
	p := &SystemPressureEvictionPlugin{}
	next := dynamic.NewConfiguration()
	resets := 0
	detector := systemPressureDetector{
		source: "additional-pressure-source",
		reset:  func(*SystemPressureEvictionPlugin) { resets++ },
		configChanged: func(old, next *dynamic.Configuration) bool {
			t.Fatal("initialization must reset without comparing an absent old config")
			return false
		},
	}
	detector.invalidate(p, nil, next, sets.NewString(), sets.NewString())
	require.Equal(t, 1, resets)
	detector.reset = nil
	detector.invalidate(p, nil, next, sets.NewString(), sets.NewString())
	require.Equal(t, 1, resets, "stateless detectors need no reset")
}

func TestSystemPressureDetectorConfigInvalidation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		change     func(*dynamic.Configuration)
		wantReset  bool
		wantChange bool
	}{
		{name: "unchanged"},
		{name: "watermark", change: func(c *dynamic.Configuration) { c.SystemFreeMemoryThresholdMinimum++ }, wantChange: true},
		{name: "kswapd rate", change: func(c *dynamic.Configuration) { c.SystemKswapdRateThreshold++ }, wantReset: true, wantChange: true},
		{name: "kswapd duration", change: func(c *dynamic.Configuration) { c.SystemKswapdRateExceedDurationThreshold++ }, wantReset: true, wantChange: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			old := dynamic.NewConfiguration()
			old.EnableSystemLevelEviction = true
			old.SystemEvictionPolicy = exprPtr("workload-mem-psi || system-kswapd-steal || system-watermark")
			next := syntax.DeepCopy(old).(*dynamic.Configuration)
			if tt.change != nil {
				tt.change(next)
			}
			require.Equal(t, tt.wantChange, systemDetectionConfigChanged(old, next))
			start := time.Now()
			p := &SystemPressureEvictionPlugin{
				detectors: systemPressureDetectors(),
				systemPressureSampleState: systemPressureSampleState{
					workloadPSIStates:              map[string]workloadPSIState{"root": {since: start}},
					kswapdStealPreviousCycleTime:   start,
					kswapdStealRateExceedStartTime: &start,
				},
				evictionTriggered:          true,
				reclaimedEvictionTriggered: true,
				detectionTime:              start,
				detectionGeneration:        10,
			}
			p.invalidateSystemDetection(old, next)
			require.Equal(t, start, p.workloadPSIStates["root"].since, "unrelated detector parameters preserve PSI")
			if tt.wantReset {
				require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
				require.Nil(t, p.kswapdStealRateExceedStartTime)
			} else {
				require.Equal(t, start, p.kswapdStealPreviousCycleTime)
				require.Equal(t, &start, p.kswapdStealRateExceedStartTime)
			}
			require.False(t, p.evictionTriggered)
			require.False(t, p.reclaimedEvictionTriggered)
			require.True(t, p.detectionTime.IsZero())
			require.Equal(t, uint64(11), p.detectionGeneration)
		})
	}
}
