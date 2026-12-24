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
	"math"
	"os"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	corepod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

type contextPSIFetcher struct {
	corepod.PodFetcherStub
	seen context.Context
}

func (f *contextPSIFetcher) GetPodList(ctx context.Context, _ func(*v1.Pod) bool) ([]*v1.Pod, error) {
	f.seen = ctx
	return nil, ctx.Err()
}

func TestSystemPSISamplingPropagatesContext(t *testing.T) {
	t.Parallel()
	if !*isolatedMemoryTest {
		runIsolatedMemoryTest(t)
		return
	}
	mockey.PatchConvey("PSI must use the sampling owner's bounded context", t, func() {
		mockey.Mock(common.CheckCgroup2UnifiedMode).Return(true).Build()
		for _, cancelDuringRead := range []bool{false, true} {
			p, _, root, h := newPSITestWithHarness(t)
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.EnableSystemLevelEviction = true
			conf.SystemEvictionPolicy = exprPtr("workload-mem-psi")
			conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
			f := &contextPSIFetcher{}
			p.metaServer.PodFetcher = f
			key := struct{}{}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key, "sampling-round"))
			p.statCgroup = func(string) (os.FileInfo, error) { return os.Stat(root) }
			// Prime root baseline on cycle 1 so cycle 2 opens the gate and calls PodFetcher.
			p.detectSystemPressures(context.Background())
			h.advance()
			h.rootHook = func(path string, dtSec float64) (cgroupMemorySnapshot, error) {
				if cancelDuringRead {
					cancel()
				}
				snap := h.rootCounters[path]
				snap.psi.someTotalUS += uint64(0.20 * dtSec * 1e6)
				snap.usage.maxBytes, snap.usage.highBytes, snap.usage.effectiveLimit = math.MaxUint64, math.MaxUint64, math.MaxUint64
				h.rootCounters[path] = snap
				return snap, nil
			}
			p.detectSystemPressures(ctx)
			if cancelDuringRead {
				// Cancellation stops before the next expensive inventory stage.
				require.Nil(t, f.seen)
			} else {
				require.NotNil(t, f.seen)
				require.Equal(t, "sampling-round", f.seen.Value(key))
				_, bounded := f.seen.Deadline()
				require.True(t, bounded)
			}
			cancel()
			require.False(t, p.evictionTriggered)
		}
	})
}

type blockingProgressFetcher struct {
	rankingPodFetcher
	entered chan struct{}
	release chan struct{}
}

func (f *blockingProgressFetcher) ResolvePodMetricTarget(ctx context.Context, p *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	select {
	case <-f.release:
		return f.rankingPodFetcher.ResolvePodMetricTarget(ctx, p)
	case <-ctx.Done():
		return metrictypes.PodMetricTarget{}, true, ctx.Err()
	}
}

func TestSystemRankingReservationPreventsConcurrentDispatch(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	conf.SystemPressureUseWholePodRanking = true
	conf.SystemPressureCoolDownPeriod = 35
	conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
	conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = nil
	p, err := makeSystemPressureEvictionPlugin(conf)
	require.NoError(t, err)
	victim := psiPod("victim")
	provider := &blockingProgressFetcher{rankingPodFetcher: rankingPodFetcher{
		PodFetcher: &corepod.PodFetcherStub{}, rankingPodTargets: rankingPodTargets{string(victim.UID): {Pod: victim, CgroupPath: "/victim", MappingRevision: 1}},
	}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	p.metaServer.PodFetcher = provider
	p.detectionConfig = conf.GetDynamicConfiguration()
	p.detectionTime = time.Now()
	p.evictionTriggered = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	request := &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{victim}, TopN: 1}
	go func() { _, err := p.GetTopEvictionPods(ctx, request); done <- err }()
	select {
	case <-provider.entered:
	case <-time.After(time.Second):
		t.Fatal("first ranking did not reach mapping")
	}
	resp, err := p.GetTopEvictionPods(context.Background(), request)
	require.NoError(t, err)
	require.Empty(t, resp.TargetPods, "concurrent ranking cannot bypass the reservation")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.True(t, p.lastEvictionTime.IsZero())
	close(provider.release)
	resp, err = p.GetTopEvictionPods(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, resp.TargetPods, 1, "canceled owner must release its reservation")
}

func TestSystemRankingFailedAttemptPreservesCooldown(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"mapping unavailable", "mapping replaced", "no eligible qos", "canceled"} {
		scenario := scenario
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			conf.SystemPressureUseWholePodRanking = true
			conf.SystemPressureCoolDownPeriod = 35
			conf.GetDynamicConfiguration().EnableSystemLevelEviction = true
			conf.GetDynamicConfiguration().SystemEvictionRankingMetrics = nil
			p, err := makeSystemPressureEvictionPlugin(conf)
			require.NoError(t, err)
			victim := psiPod("victim")
			provider := rankingPodFetcher{PodFetcher: &corepod.PodFetcherStub{}, rankingPodTargets: rankingPodTargets{string(victim.UID): {Pod: victim, CgroupPath: "/victim", MappingRevision: 1}}}
			p.metaServer.PodFetcher = provider
			p.detectionConfig = conf.GetDynamicConfiguration()
			p.detectionTime = time.Now()
			p.evictionTriggered = true
			previous := time.Now().Add(-time.Minute)
			p.lastEvictionTime = previous
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch scenario {
			case "mapping unavailable":
				provider.rankingPodTargets[string(victim.UID)] = metrictypes.PodMetricTarget{Pod: victim}
			case "mapping replaced":
				p.metaServer.PodFetcher = &changingRankingFetcher{rankingPodFetcher: provider}
			case "no eligible qos":
				p.evictionTriggered = false
				p.reclaimedEvictionTriggered = true
			case "canceled":
				p.metaServer.PodFetcher = &publicationRankingFetcher{publish: cancel}
			}
			request := &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{victim}, TopN: 1}
			resp, err := p.GetTopEvictionPods(ctx, request)
			if scenario == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.Empty(t, resp.TargetPods)
			}
			require.Equal(t, previous, p.lastEvictionTime, "a failed selection must not consume successful-selection cooldown")
			// Recovery must be immediately selectable, while a successful selection
			// still retains the existing cooldown and prevents duplicate dispatch.
			provider.rankingPodTargets[string(victim.UID)] = metrictypes.PodMetricTarget{Pod: victim, CgroupPath: "/victim", MappingRevision: 2}
			p.metaServer.PodFetcher = provider
			p.evictionTriggered, p.reclaimedEvictionTriggered = true, false
			p.detectionTime = time.Now()
			resp, err = p.GetTopEvictionPods(context.Background(), request)
			require.NoError(t, err)
			require.Len(t, resp.TargetPods, 1)
			require.Equal(t, victim.UID, resp.TargetPods[0].UID)
			successful := p.lastEvictionTime
			require.True(t, successful.After(previous))
			resp, err = p.GetTopEvictionPods(context.Background(), request)
			require.NoError(t, err)
			require.Empty(t, resp.TargetPods)
			require.Equal(t, successful, p.lastEvictionTime)
		})
	}
}
