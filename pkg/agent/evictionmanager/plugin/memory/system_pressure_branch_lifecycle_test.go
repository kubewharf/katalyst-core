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

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
)

func TestSystemPressureBranchMetricsConfigLifecycle(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	conf := dynamic.NewConfiguration()
	conf.EnableSystemLevelEviction = true
	conf.SystemEvictionPolicy = exprPtr("system-watermark && system-kswapd-steal")
	conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
	emitter := &branchMetrics{}
	p := &SystemPressureEvictionPlugin{systemPressureEnv: systemPressureEnv{emitter: emitter, dynamicConfig: dynamic.NewDynamicAgentConfiguration(), syncPeriod: time.Minute}}
	p.dynamicConfig.SetDynamicConfiguration(conf)
	var switchDuringSample *dynamic.Configuration
	hit, valid := true, true
	reads := make(map[string]int)
	for _, source := range []string{"system-watermark", "system-kswapd-steal", "workload-mem-psi"} {
		source := source
		p.detectors = append(p.detectors, systemPressureDetector{
			source: source,
			sample: func(context.Context, *SystemPressureEvictionPlugin, *dynamic.Configuration) (systemPressureResult, error) {
				reads[source]++
				if source == "system-kswapd-steal" && switchDuringSample != nil {
					p.dynamicConfig.SetDynamicConfiguration(switchDuringSample)
					switchDuringSample = nil
				}
				return systemPressureResult{fullEviction: hit, reclaimedEviction: hit}, nil
			},
			valid: func(*SystemPressureEvictionPlugin, *dynamic.Configuration, time.Time, *pressureForecast) bool {
				return valid
			},
		})
	}
	p.detectSystemPressures(context.Background())
	require.Len(t, emitter.calls, 1)
	require.Equal(t, "system-watermark_and_system-kswapd-steal", emitter.calls[0].branch)
	require.Zero(t, reads["workload-mem-psi"], "unreferenced detectors must remain unsampled")

	// Consumers revoke invalid results without emitting another detection count.
	valid = false
	resp, err := p.ThresholdMet(context.Background(), &pluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
	require.Len(t, emitter.calls, 1)
	valid = true

	next := dynamic.NewConfiguration()
	next.EnableSystemLevelEviction = true
	next.SystemEvictionPolicy = exprPtr("workload-mem-psi")
	next.SystemReclaimedEvictionPolicy = exprPtr("disabled")
	switchDuringSample = next
	p.detectSystemPressures(context.Background())
	require.Len(t, emitter.calls, 1, "discarded old-config samples must not emit branch metrics")
	require.True(t, p.detectionTime.IsZero())
	p.detectSystemPressures(context.Background())
	require.Len(t, emitter.calls, 2)
	require.Equal(t, "workload-mem-psi", emitter.calls[1].branch)
	require.Len(t, p.evictionPolicy.branches, 1)

	invalid := dynamic.NewConfiguration()
	invalid.EnableSystemLevelEviction = true
	invalid.SystemEvictionPolicy = exprPtr("invalid")
	invalid.SystemReclaimedEvictionPolicy = exprPtr("system-watermark")
	p.dynamicConfig.SetDynamicConfiguration(invalid)
	p.detectSystemPressures(context.Background())
	require.Empty(t, p.evictionPolicy.branches)
	require.False(t, p.evictionTriggered)
	require.True(t, p.reclaimedEvictionTriggered)
	require.Len(t, emitter.calls, 3)
	require.Equal(t, "reclaimed_eviction", emitter.calls[2].signal)

	hit = false
	p.detectSystemPressures(context.Background())
	require.Len(t, emitter.calls, 3, "false branches must not emit zeros")
	disabled := dynamic.NewConfiguration()
	disabled.EnableSystemLevelEviction = false
	p.dynamicConfig.SetDynamicConfiguration(disabled)
	previousReads := reads["system-watermark"]
	p.detectSystemPressures(context.Background())
	require.Equal(t, previousReads, reads["system-watermark"])
	require.Len(t, emitter.calls, 3, "disabled detection must not emit branch metrics")
}
