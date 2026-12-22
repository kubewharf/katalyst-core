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
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

type numaDomainTestFetcher struct {
	pod.PodFetcherStub
	calls       int
	strictReads int
	err         error
}

func (f *numaDomainTestFetcher) GetPodList(ctx context.Context, filter func(*v1.Pod) bool) ([]*v1.Pod, error) {
	f.calls++
	if ctx.Value(pod.StrictBypassCacheKey) == pod.BypassCacheTrue {
		f.strictReads++
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.PodFetcherStub.GetPodList(ctx, filter)
}

func domainTestPod(qos, binding string) *v1.Pod {
	p := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{apiconsts.PodAnnotationQoSLevelKey: qos}},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	if binding != "" {
		p.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = binding
	}
	return p
}

func TestNumaEvictionUsesSustainedPressureAndDomainAvailableMemory(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	cfg := conf.GetDynamicConfiguration()
	cfg.NumaSafeAvailableEvictionGateEnabled = true
	cfg.NumaSafeAvailableConsecutiveTimes = 1
	p, err := makeNumaPressureEvictionPlugin(conf)
	require.NoError(t, err)
	p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
	fetcher := &numaDomainTestFetcher{}
	fetcher.PodList = []*v1.Pod{
		domainTestPod(apiconsts.PodAnnotationQoSLevelDedicatedCores, "0"),
		domainTestPod(apiconsts.PodAnnotationQoSLevelSharedCores, ""),
	}
	p.metaServer.SetPodFetcher(fetcher)
	sample := func(free uint64) numaZoneSample {
		return numaZoneSample{Free: free, Min: 10, MinValid: true, Low: 100, LowValid: true, FileInactive: 100}
	}
	check := func(free0, free1, free2, free3 uint64, calls, action0, action1 int) {
		t.Helper()
		setNumaTestSnapshot(p, map[int]numaZoneSample{
			0: sample(free0), 1: sample(free1), 2: sample(free2), 3: sample(free3),
		})
		resp, err := p.ThresholdMet(context.Background(), &pluginapi.GetThresholdMetRequest{})
		require.NoError(t, err)
		require.Equal(t, calls, fetcher.calls)
		require.Zero(t, fetcher.strictReads, "domain evaluation must not force a kubelet refresh")
		require.Equal(t, action0, p.state.plan.decisions[0].action)
		require.Equal(t, action1, p.state.plan.decisions[1].action)
		want := pluginapi.ThresholdMetType_NOT_MET
		if action0 != actionNoop || action1 != actionNoop {
			want = pluginapi.ThresholdMetType_HARD_MET
		}
		require.Equal(t, want, resp.MetType)
	}
	check(30, 30, 150, 150, 0, actionNoop, actionNoop)
	check(30, 30, 150, 150, 1, actionReclaimedEviction, actionNoop)
	check(30, 30, 150, 150, 2, actionEviction, actionNoop)
	// Rebinding makes NUMA 1 lose access to the available memory on NUMAs 2 and 3.
	// It can evict at the higher tier immediately because local pressure persisted.
	fetcher.PodList = []*v1.Pod{domainTestPod(apiconsts.PodAnnotationQoSLevelDedicatedCores, "0,1")}
	check(30, 30, 150, 150, 3, actionEviction, actionEviction)
	fetcher.err = errors.New("inventory unavailable")
	check(1, 30, 150, 150, 4, actionEviction, actionNoop)
	cfg.NumaSafeAvailableEvictionGateEnabled = false
	check(30, 30, 150, 150, 4, actionNoop, actionNoop)
}

func TestNumaEvictionKeepsEmergencyIndependentOfLow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		enhanced     bool
		threshold    int
		initialCount int
		sample       numaZoneSample
		want         pluginapi.ThresholdMetType
	}{
		{
			name: "gate disabled with valid zero threshold", threshold: 0,
			sample: numaZoneSample{Free: 100, Min: 10, MinValid: true, Low: 50, LowValid: true},
			want:   pluginapi.ThresholdMetType_NOT_MET,
		},
		{
			name: "recovered watermarks with residual count", threshold: 1, initialCount: 5,
			sample: numaZoneSample{Free: 100, Min: 10, MinValid: true, Low: 50, LowValid: true},
			want:   pluginapi.ThresholdMetType_NOT_MET,
		},
		{
			name: "known free below min despite missing low", enhanced: true, threshold: 4,
			sample: numaZoneSample{Free: 5, Min: 10, MinValid: true},
			want:   pluginapi.ThresholdMetType_HARD_MET,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conf := makeConf()
			cfg := conf.GetDynamicConfiguration()
			cfg.NumaSafeAvailableEvictionGateEnabled = tc.enhanced
			cfg.NumaFreeBelowWatermarkTimesThreshold = tc.threshold
			p, err := makeNumaPressureEvictionPlugin(conf)
			require.NoError(t, err)
			p.memGuardPages, p.memGapPages, p.memLowReservePages = 0, 0, 0
			for _, numaID := range p.metaServer.CPUDetails.NUMANodes().ToSliceNoSortInt() {
				p.state.pressureCounts[numaID] = tc.initialCount
			}
			setNumaTestSnapshot(p, map[int]numaZoneSample{
				0: tc.sample, 1: tc.sample, 2: tc.sample, 3: tc.sample,
			})
			fetcher := &numaDomainTestFetcher{err: errors.New("unexpected inventory access")}
			p.metaServer.SetPodFetcher(fetcher)
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, resp.MetType)
			hasAction := false
			for _, decision := range p.state.plan.decisions {
				hasAction = hasAction || decision.action != actionNoop
			}
			require.Equal(t, hasAction, p.state.hasAction(), "pressure must reflect the final action map")
			require.Zero(t, fetcher.calls)
		})
	}
}

func TestBuildNumaDomains(t *testing.T) {
	t.Parallel()
	dedicated := func(bind string) *v1.Pod { return domainTestPod(apiconsts.PodAnnotationQoSLevelDedicatedCores, bind) }
	shared := func(bind string) *v1.Pod { return domainTestPod(apiconsts.PodAnnotationQoSLevelSharedCores, bind) }
	inactive := dedicated("2")
	inactive.Status.Phase = v1.PodSucceeded
	reclaimed := domainTestPod(apiconsts.PodAnnotationQoSLevelReclaimedCores, "1")
	requested := shared("")
	requested.Annotations[apiconsts.PodAnnotationMemoryEnhancementKey] = fmt.Sprintf(`{"%s":"%s"}`,
		apiconsts.PodAnnotationMemoryEnhancementNumaBinding, apiconsts.PodAnnotationMemoryEnhancementNumaBindingEnable)
	emptyResult := shared("")
	emptyResult.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = ""
	for _, tc := range []struct {
		name  string
		nodes []int
		pods  []*v1.Pod
		want  []string // one canonical set per NUMA in nodes order
	}{
		{"DNB and ordinary shared", []int{0, 1, 2, 3}, []*v1.Pod{dedicated("0"), shared(""), dedicated("0"), shared("-1")}, []string{"0", "1-3", "1-3", "1-3"}},
		{"exclusive DNB and shared", []int{0, 1, 2, 3}, []*v1.Pod{dedicated("2,0,2"), shared("")}, []string{"0,2", "1,3", "0,2", "1,3"}},
		{"overlap constrains just common NUMA", []int{0, 1, 2, 3}, []*v1.Pod{shared(""), dedicated("0"), dedicated("0,1")}, []string{"0", "0-1", "2-3", "2-3"}},
		{"sparse SNB topology", []int{0, 2, 5}, []*v1.Pod{shared("2"), shared("")}, []string{"0,5", "2", "0,5"}},
		{"no explicit bindings", []int{0, 1, 2}, []*v1.Pod{shared(""), inactive, reclaimed, nil}, []string{"0-2", "0-2", "0-2"}},
		{"uncovered NUMA", []int{0, 1, 2}, []*v1.Pod{dedicated("0,1")}, []string{"0-1", "0-1", "2"}},
		{"empty unbound pool", []int{0, 1}, []*v1.Pod{dedicated("0"), shared("1"), shared("")}, []string{"0", "1"}},
		{"missing requested placement", []int{0, 1}, []*v1.Pod{requested}, nil},
		{"malformed placement", []int{0, 1}, []*v1.Pod{dedicated("0-1")}, nil},
		{"out of topology", []int{0, 1}, []*v1.Pod{dedicated("0,2")}, nil},
		{"empty explicit result", []int{0, 1}, []*v1.Pod{emptyResult}, nil},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			domains, err := buildNumaDomains(machine.NewCPUSet(tc.nodes...), tc.pods, generic.NewQoSConfiguration())
			if tc.want == nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, domains, len(tc.nodes))
			for i, id := range tc.nodes {
				require.Equal(t, tc.want[i], domains[id].String(), "NUMA %d", id)
			}
		})
	}
}

func TestNumaDomainUsesTargetLowAndStrictDiscountedLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		factor        float64
		domainMissing bool
		want          int
	}{
		{0, false, actionReclaimedEviction},
		{0.5, false, actionNoop},
		{1, false, actionNoop},
		{0.25, false, actionReclaimedEviction},
		{0, true, actionNoop},
	} {
		tc := tc
		t.Run(fmt.Sprintf("factor=%g/missing=%t", tc.factor, tc.domainMissing), func(t *testing.T) {
			t.Parallel()
			p, err := makeNumaPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			p.metaServer.SetPodFetcher(&pod.PodFetcherStub{PodList: []*v1.Pod{
				domainTestPod(apiconsts.PodAnnotationQoSLevelDedicatedCores, "0,1"),
			}})
			p.state.plan.decisions[0] = numaEvictionDecision{
				action: actionReclaimedEviction, watermark: &numaWatermarkSnapshot{valid: true, free: 40, min: 10, low: 100},
			}
			samples := map[int]numaZoneSample{
				0: {Free: 40, Low: 100, LowValid: true, FileInactive: 100},
				1: {Free: 100, Low: 25, LowValid: true, SlabReclaimable: 20},
				// NUMAs 2 and 3 have no samples, but are outside the domain.
			}
			if tc.domainMissing {
				delete(samples, 1)
			}
			p.applyNumaDomainGate(context.Background(), machine.NewCPUSet(0, 1, 2, 3), samples, tc.factor)
			require.Equal(t, tc.want, p.state.plan.decisions[0].action)
		})
	}
}
