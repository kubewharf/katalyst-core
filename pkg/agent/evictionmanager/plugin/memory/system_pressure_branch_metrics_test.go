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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func TestSystemPressureBranchTagFormatting(t *testing.T) {
	t.Parallel()
	require.Equal(t, "signal", metricsTagKeySignal)
	require.Equal(t, "full_eviction", metricsTagValueSignalFullEviction)
	require.Equal(t, "reclaimed_eviction", metricsTagValueSignalReclaimedEviction)
	for _, test := range []struct {
		expression string
		want       string
	}{
		{"system-watermark &&\n system-kswapd-steal", "system-watermark_and_system-kswapd-steal"},
		{"(workload-mem-psi || system-watermark) && system-kswapd-steal", "_lp_workload-mem-psi_or_system-watermark_rp__and_system-kswapd-steal"},
	} {
		test := test
		t.Run(test.expression, func(t *testing.T) {
			t.Parallel()
			var policy systemPressurePolicy
			policy.refresh("full", exprPtr(test.expression), "disabled", evictionconfig.ParseSystemEvictionPolicy)
			require.NoError(t, policy.err)
			require.Len(t, policy.branches, 1)
			require.Equal(t, test.want, policy.branches[0].tag)
			require.Regexp(t, regexp.MustCompile(`^[a-zA-Z0-9_-]+$`), policy.branches[0].tag)
			cached := policy.branches[0].expr
			policy.refresh("full", exprPtr(test.expression), "disabled", evictionconfig.ParseSystemEvictionPolicy)
			require.Same(t, cached, policy.branches[0].expr)
			policy.refresh("full", exprPtr("invalid"), "disabled", evictionconfig.ParseSystemEvictionPolicy)
			require.Error(t, policy.err)
			require.Empty(t, policy.branches, "invalid config must discard previous branches")
		})
	}
	long := strings.TrimSuffix(strings.Repeat("system-watermark&&", 24), "&&")
	var policy systemPressurePolicy
	policy.refresh("full", &long, "disabled", evictionconfig.ParseSystemEvictionPolicy)
	require.NoError(t, policy.err)
	require.Len(t, policy.branches, 1)
	require.Regexp(t, `^expr_[a-f0-9]{64}$`, policy.branches[0].tag)
	require.LessOrEqual(t, len(policy.branches[0].tag), 255)
}

func TestFormatSystemPressureDecisionIncludesAllInputsAndReasons(t *testing.T) {
	t.Parallel()
	now := time.Now()
	p := &SystemPressureEvictionPlugin{
		detectionGeneration:        42,
		evictionTriggered:          true,
		reclaimedEvictionTriggered: false,
		detectors: []systemPressureDetector{
			{
				source:   evictionconfig.SystemEvictionTriggerSystemWatermark,
				sampled:  true,
				result:   systemPressureResult{fullEviction: false},
				forecast: pressureForecast{at: now.Add(-2 * time.Second), expiresAt: now.Add(8 * time.Second), rate: 512, compensation: 1024, hit: true},
				detail: systemPressureSourceDetail{
					raw:          "free=100 total=1000 reclaimed_avail=150 full_avail=150 scale_factor=10",
					threshold:    "min=200 scale=1 effective=200 reclaimed_factor=0 full_factor=0.5",
					compensation: "hit=true rate_bps=512.0 bytes=1024.0 expires_at=2026-12-20T00:00:00Z",
					sampleTime:   now.Add(-500 * time.Millisecond),
				},
			},
			{
				source:  evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory,
				sampled: true,
				detail: systemPressureSourceDetail{
					raw:        "",
					threshold:  "",
					sampleTime: now.Add(-1200 * time.Millisecond),
					err:        "kubelet memory configuration unavailable",
				},
			},
		},
	}
	p.evictionPolicy.refresh("full", exprPtr("system-watermark || kubelet-allocatable-memory"), "disabled", evictionconfig.ParseSystemEvictionPolicy)
	p.reclaimedPolicy.refresh("reclaimed", exprPtr("disabled"), "disabled", evictionconfig.ParseSystemReclaimedEvictionPolicy)

	line := p.formatSystemPressureDecision(now)
	require.Contains(t, line, "generation=42")
	require.Contains(t, line, "evictionTriggered=true")
	require.Contains(t, line, "fullReasons=[system-watermark]")
	require.Contains(t, line, "source=system-watermark")
	require.Contains(t, line, "free=100 total=1000")
	require.Contains(t, line, "effective=200")
	require.Contains(t, line, "compensation=[hit=true rate_bps=512.0 bytes=1024.0")
	require.Contains(t, line, "forecast_hit=true")
	require.Contains(t, line, "source=kubelet-allocatable-memory")
	require.Contains(t, line, "err=\"kubelet memory configuration unavailable\"")
	require.Contains(t, line, "sample_age_ms=500.")
}

type branchMetricCall struct {
	signal string
	branch string
	value  int64
	kind   metrics.MetricTypeName
}

type branchMetrics struct {
	metrics.DummyMetrics
	calls []branchMetricCall
}

func (m *branchMetrics) StoreInt64(name string, value int64, kind metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name == metricsNameSystemPressurePolicyBranch {
		call := branchMetricCall{value: value, kind: kind}
		for _, tag := range tags {
			switch tag.Key {
			case metricsTagKeySignal:
				call.signal = tag.Val
			case metricsTagKeyBranch:
				call.branch = tag.Val
			}
		}
		m.calls = append(m.calls, call)
	}
	return nil
}

func TestSystemPressurePolicyBranchMetrics(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	for _, test := range []struct {
		name string
		psi  systemPressureResult
		wm   systemPressureResult
		ks   systemPressureResult
		err  error
		want []branchMetricCall
	}{
		{
			"multiple full branches despite OR short circuit",
			systemPressureResult{fullEviction: true},
			systemPressureResult{fullEviction: true},
			systemPressureResult{fullEviction: true},
			nil,
			[]branchMetricCall{{"full_eviction", "workload-mem-psi", 1, metrics.MetricTypeNameCount}, {"full_eviction", "system-watermark_and_system-kswapd-steal", 1, metrics.MetricTypeNameCount}},
		},
		{
			"full and reclaimed independently",
			systemPressureResult{},
			systemPressureResult{fullEviction: true, reclaimedEviction: true},
			systemPressureResult{reclaimedEviction: true},
			nil,
			[]branchMetricCall{{"reclaimed_eviction", "system-watermark_and_system-kswapd-steal", 1, metrics.MetricTypeNameCount}},
		},
		{"missing signal does not satisfy AND", systemPressureResult{}, systemPressureResult{fullEviction: true}, systemPressureResult{}, errors.New("missing sample"), nil},
		{
			"partial PSI error retains reliable pressure",
			systemPressureResult{fullEviction: true},
			systemPressureResult{},
			systemPressureResult{},
			errors.New("partial source failure"),
			[]branchMetricCall{{"full_eviction", "workload-mem-psi", 1, metrics.MetricTypeNameCount}},
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			conf := dynamic.NewConfiguration()
			conf.EnableSystemLevelEviction = true
			conf.SystemEvictionPolicy = exprPtr("workload-mem-psi || (system-watermark && system-kswapd-steal) || workload-mem-psi")
			conf.SystemReclaimedEvictionPolicy = exprPtr("system-watermark && system-kswapd-steal")
			emitter := &branchMetrics{}
			reads := 0
			p := &SystemPressureEvictionPlugin{systemPressureEnv: systemPressureEnv{emitter: emitter, dynamicConfig: dynamic.NewDynamicAgentConfiguration(), syncPeriod: time.Second, coolDownPeriod: 35}}
			p.dynamicConfig.SetDynamicConfiguration(conf)
			for _, sample := range []struct {
				source string
				result systemPressureResult
			}{{"workload-mem-psi", test.psi}, {"system-watermark", test.wm}, {"system-kswapd-steal", test.ks}} {
				sample := sample
				p.detectors = append(p.detectors, systemPressureDetector{source: sample.source, sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
					reads++
					return sample.result, test.err
				}})
			}
			p.detectSystemPressures(context.Background())
			require.Equal(t, test.want, emitter.calls)
			require.Equal(t, test.psi.fullEviction || test.wm.fullEviction && test.ks.fullEviction, p.evictionTriggered)
			require.Equal(t, test.wm.reclaimedEviction && test.ks.reclaimedEviction, p.reclaimedEvictionTriggered)
			require.Equal(t, 3, reads, "branch observation must not resample sources")
			p.lastEvictionTime = time.Now()
			_, err := p.ThresholdMet(context.Background(), &pluginapi.GetThresholdMetRequest{})
			require.NoError(t, err)
			_, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{{}}})
			require.NoError(t, err)
			require.Equal(t, test.want, emitter.calls, "decision consumers must not emit another branch count")
			p.detectSystemPressures(context.Background())
			require.Equal(t, append(append([]branchMetricCall(nil), test.want...), test.want...), emitter.calls)
		})
	}
}
