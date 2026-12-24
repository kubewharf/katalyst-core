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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	corepod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func TestMappingErrorSummaryBoundsTextAndPreservesCauses(t *testing.T) {
	t.Parallel()
	first, last := errors.New("unavailable"), errors.New("identity changed")
	var summary mappingErrorSummary
	for i := 0; i < 800; i++ {
		err := first
		if i == 799 {
			err = last
		}
		summary.add(fmt.Sprintf("uid-%d", i), err)
	}
	require.ErrorIs(t, summary.err(), first)
	require.ErrorIs(t, summary.err(), last)
	require.Contains(t, summary.Error(), "failures=800")
	require.Less(t, len(summary.Error()), 512)
	require.NotContains(t, summary.Error(), "uid-799")
	var empty mappingErrorSummary
	require.NoError(t, empty.err())
	require.Empty(t, empty.Error())
}

func TestPSITargetErrorsHaveBoundedText(t *testing.T) {
	t.Parallel()
	p, f, _ := newPSITest(t)
	for i := 0; i < 800; i++ {
		pod := psiPod(fmt.Sprintf("uid-%d", i))
		f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/fixture"})
	}
	cause := errors.New("inventory unavailable")
	f.resolve = func(metrictypes.PodMetricTarget) (metrictypes.PodMetricTarget, error) {
		return metrictypes.PodMetricTarget{}, cause
	}
	targets, err := p.psiTargets(context.Background())
	require.Empty(t, targets)
	require.ErrorIs(t, err, cause)
	require.Less(t, len(err.Error()), 512, "one inventory failure must not render 800 UID errors")
}

func TestPSITargetCancellationStopsResolution(t *testing.T) {
	t.Parallel()
	p, f, _ := newPSITest(t)
	for i := 0; i < 800; i++ {
		pod := psiPod(fmt.Sprintf("uid-%d", i))
		f.targets = append(f.targets, metrictypes.PodMetricTarget{Pod: pod, CgroupPath: "/fixture"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	f.resolve = func(target metrictypes.PodMetricTarget) (metrictypes.PodMetricTarget, error) {
		calls++
		cancel()
		return target, nil
	}
	targets, err := p.psiTargets(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, targets)
	require.Equal(t, 1, calls)
}

type canceledRankingFetcher struct {
	corepod.PodFetcherStub
	calls int
}

func (f *canceledRankingFetcher) ResolvePodMetricTarget(context.Context, *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	f.calls++
	return metrictypes.PodMetricTarget{}, true, context.Canceled
}

func (*canceledRankingFetcher) GetPodMetricTargets(context.Context) ([]metrictypes.PodMetricTarget, error) {
	return nil, nil
}

func TestCanceledSystemRankingDoesNotResolveInventory(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	conf.SystemPressureUseWholePodRanking = true
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	f := &canceledRankingFetcher{}
	p.metaServer.PodFetcher = f
	p.evictionTriggered = true
	p.detectionConfig = conf.GetDynamicConfiguration()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := p.GetTopEvictionPods(ctx, &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("one")}, TopN: 1})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, resp)
	require.Zero(t, f.calls)
	require.True(t, p.lastEvictionTime.IsZero())
}

type selectionStageRecorder struct {
	metrics.DummyMetrics
	results map[string]string
	count   int
}

func (r *selectionStageRecorder) StoreInt64(name string, value int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name == "memory_eviction_selection_result_count" {
		r.count += int(value)
	}
	return nil
}

func (r *selectionStageRecorder) StoreFloat64(name string, value float64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name != "memory_eviction_selection_duration_ms" {
		return nil
	}
	stage, result := "", ""
	for _, tag := range tags {
		if tag.Key == "stage" {
			stage = tag.Val
		}
		if tag.Key == "result" {
			result = tag.Val
		}
	}
	r.results[stage] = result
	return nil
}

type publicationRankingFetcher struct {
	corepod.PodFetcherStub
	publish func()
	calls   int
}

func (f *publicationRankingFetcher) ResolvePodMetricTarget(_ context.Context, p *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	f.calls++
	if f.calls == 1 {
		f.publish()
	}
	return metrictypes.PodMetricTarget{Pod: p, CgroupPath: "/fixture", MappingRevision: 1}, true, nil
}

func (*publicationRankingFetcher) GetPodMetricTargets(context.Context) ([]metrictypes.PodMetricTarget, error) {
	return nil, nil
}

func TestSystemRankingRecordsGenerationDiscardWithoutChangingCooldown(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"generation_changed", "config_changed", "detection_stale"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			testSystemRankingDiscard(t, change)
		})
	}
}

func testSystemRankingDiscard(t *testing.T, change string) {
	t.Helper()
	conf := makeConf()
	conf.SystemPressureUseWholePodRanking = true
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = nil
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	p.detectionConfig = conf.GetDynamicConfiguration()
	p.evictionTriggered = true
	p.detectionTime = time.Now()
	r := &selectionStageRecorder{results: map[string]string{}}
	p.emitter = r
	f := &publicationRankingFetcher{publish: func() {
		switch change {
		case "generation_changed":
			p.Lock()
			p.detectionGeneration++
			p.Unlock()
		case "config_changed":
			next := makeConf().GetDynamicConfiguration()
			p.dynamicConfig.SetDynamicConfiguration(next)
		case "detection_stale":
			p.Lock()
			p.detectionTime = time.Time{}
			p.Unlock()
		}
	}}
	p.metaServer.PodFetcher = f
	resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("one")}, TopN: 1})
	require.NoError(t, err)
	require.Empty(t, resp.TargetPods)
	require.Equal(t, change, r.results["total"])
	require.Equal(t, 1, r.count)
	require.Equal(t, "completed", r.results["mapping"])
	require.Equal(t, "completed", r.results["ranking"])
	require.True(t, p.lastEvictionTime.IsZero())
}

func TestMappingSummaryLongCause(t *testing.T) {
	t.Parallel()
	var summary mappingErrorSummary
	summary.add(strings.Repeat("x", 1024), errors.New(strings.Repeat("y", 4096)))
	require.Less(t, len(summary.Error()), 512)
}
