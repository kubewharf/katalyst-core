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
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func TestSystemKswapdIntegerDeltaAndRecovery(t *testing.T) {
	t.Parallel()
	p, err := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	p.syncPeriod = 10 * time.Second
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.SystemKswapdRateThreshold = 1
	conf.SystemKswapdRateExceedDurationThreshold = 10
	start := time.Now().Add(-20 * time.Second)
	const base uint64 = 1 << 63
	setKswapdTestSample(p, base, start)
	result, err := p.detectSystemKswapdStealPressure(conf)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{}, result)
	setKswapdTestSample(p, base+10, start.Add(10*time.Second))
	result, err = p.detectSystemKswapdStealPressure(conf)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{fullEviction: true, reclaimedEviction: true}, result)

	p.readKswapdSteal = func() (uint64, time.Time, error) { return 0, time.Time{}, os.ErrNotExist }
	result, err = p.detectSystemKswapdStealPressure(conf)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, systemPressureResult{}, result)
	require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
	require.Nil(t, p.kswapdStealRateExceedStartTime)

	setKswapdTestSample(p, base+1000, start.Add(11*time.Second))
	result, err = p.detectSystemKswapdStealPressure(conf)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{}, result, "recovery establishes a new baseline, not a rate across the failure")
	setKswapdTestSample(p, base+1010, start.Add(20*time.Second))
	result, err = p.detectSystemKswapdStealPressure(conf)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{}, result, "nine seconds must not inherit the old duration")
	conf.SystemKswapdRateExceedDurationThreshold = 0
	setKswapdTestSample(p, base+1010, time.Now())
	result, err = p.detectSystemKswapdStealPressure(conf)
	require.NoError(t, err)
	require.Equal(t, systemPressureResult{}, result, "a successful read with no reclaim is low pressure")
	require.Nil(t, p.kswapdStealRateExceedStartTime)
}

func TestSystemKswapdLocalSamplingBoundary(t *testing.T) {
	t.Parallel()
	p, err := makeSystemPressureEvictionPlugin(makeConf())
	require.NoError(t, err)
	p.useWholePodRanking = true
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.EnableSystemLevelEviction = true
	conf.SystemEvictionPolicy = exprPtr("system-kswapd-steal || system-kswapd-steal")
	conf.SystemReclaimedEvictionPolicy = exprPtr("system-kswapd-steal")
	conf.SystemKswapdRateThreshold = 1
	conf.SystemKswapdRateExceedDurationThreshold = 0
	conf.SystemEvictionRankingMetrics = nil
	counter, at, reads := uint64(0), time.Now().Add(-time.Second), 0
	p.readKswapdSteal = func() (uint64, time.Time, error) {
		reads++
		return counter, at, nil
	}
	mf := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
	mf.SetNodeMetric(consts.MetricMemKswapdstealSystem, utilmetric.MetricData{Value: -1})
	p.detectSystemPressures(context.Background())
	require.Equal(t, 1, reads)
	require.False(t, p.evictionTriggered)
	counter, at = 1000, time.Now()
	p.detectSystemPressures(context.Background())
	require.Equal(t, 2, reads, "the policy union samples the detector once per round")
	require.True(t, p.evictionTriggered)
	require.True(t, p.reclaimedEvictionTriggered)
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
	_, err = p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("p")}, TopN: 1})
	require.NoError(t, err)
	require.Equal(t, 2, reads, "threshold and victim selection do not collect procfs")

	next := syntax.DeepCopy(conf).(*dynamic.Configuration)
	next.SystemEvictionPolicy = exprPtr("disabled")
	next.SystemReclaimedEvictionPolicy = exprPtr("disabled")
	p.dynamicConfig.SetDynamicConfiguration(next)
	p.detectSystemPressures(context.Background())
	require.Equal(t, 2, reads)
	require.True(t, p.kswapdStealPreviousCycleTime.IsZero())
	next = syntax.DeepCopy(conf).(*dynamic.Configuration)
	next.EnableSystemLevelEviction = false
	p.dynamicConfig.SetDynamicConfiguration(next)
	p.detectSystemPressures(context.Background())
	require.Equal(t, 2, reads, "disabled nodes never read the counter")
}
