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

package evictionmanager

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	clocktesting "k8s.io/utils/clock/testing"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	endpointpkg "github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/endpoint"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/podkiller"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/record"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/rule"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/config"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	metaagent "github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	metapod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

type scenarioSnapshotFetcher struct {
	node     *v1.Node
	observed time.Time
	err      error
	called   chan struct{}
	blocking bool
}

func (f *scenarioSnapshotFetcher) Run(context.Context) {}
func (f *scenarioSnapshotFetcher) GetNode(ctx context.Context) (*v1.Node, error) {
	n, _, err := f.GetNodeSnapshot(ctx)
	return n, err
}

func (f *scenarioSnapshotFetcher) GetNodeSnapshot(ctx context.Context) (*v1.Node, time.Time, error) {
	if f.called != nil {
		f.called <- struct{}{}
	}
	if f.blocking {
		<-ctx.Done()
		return nil, time.Time{}, ctx.Err()
	}
	return f.node, f.observed, f.err
}

func scenarioProvider(t *testing.T) (*nodeMetricTags, *scenarioSnapshotFetcher, *clocktesting.FakeClock) {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := &scenarioSnapshotFetcher{node: &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"scenario": "A"}}}, observed: now}
	c := &evictionconfig.GenericEvictionConfiguration{NodeMetricLabels: map[string]string{"scenario": "node_scenario"}, NodeMetricRefreshPeriod: 5 * time.Second, NodeMetricMaxAge: 30 * time.Second, NodeMetricFetchTimeout: time.Second}
	p, err := newNodeMetricTags(c, f, "node-a")
	require.NoError(t, err)
	fc := clocktesting.NewFakeClock(now)
	p.clock = fc
	return p, f, fc
}

func TestNodeMetricTagsFreshnessAndChanges(t *testing.T) {
	t.Parallel()
	p, f, fc := scenarioProvider(t)
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
	p.refresh(context.Background())
	frozen := p.snapshot()
	require.Equal(t, "A", metricTagsToMap(frozen)["node_scenario"])
	frozen[0].Val = "mutated"
	require.Equal(t, "A", metricTagsToMap(p.snapshot())["node_scenario"])
	fc.Step(5 * time.Second)
	f.node.Labels["scenario"] = "B"
	f.observed = fc.Now()
	p.refresh(context.Background())
	require.Equal(t, "B", metricTagsToMap(p.snapshot())["node_scenario"])
	f.node.Labels["scenario"] = "old"
	f.observed = fc.Now().Add(-time.Second)
	p.refresh(context.Background())
	require.Equal(t, "B", metricTagsToMap(p.snapshot())["node_scenario"])
	delete(f.node.Labels, "scenario")
	fc.Step(time.Second)
	f.observed = fc.Now()
	p.refresh(context.Background())
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
	f.node.Labels["scenario"] = "C"
	fc.Step(time.Second)
	f.observed = fc.Now()
	p.refresh(context.Background())
	f.err = errors.New("source unavailable")
	p.refresh(context.Background())
	require.Equal(t, "C", metricTagsToMap(p.snapshot())["node_scenario"])
	fc.Step(30 * time.Second)
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
	// A cached success keeps the old source timestamp; it cannot renew freshness.
	f.err = nil
	p.refresh(context.Background())
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
	f.observed = fc.Now()
	p.refresh(context.Background())
	require.Equal(t, "C", metricTagsToMap(p.snapshot())["node_scenario"])
}

func TestNodeMetricTagsRejectInvalidObservation(t *testing.T) {
	t.Parallel()
	p, f, fc := scenarioProvider(t)
	p.refresh(context.Background())
	f.node = &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{"scenario": "wrong"}}}
	fc.Step(time.Second)
	f.observed = fc.Now()
	p.refresh(context.Background())
	require.Equal(t, "A", metricTagsToMap(p.snapshot())["node_scenario"])
	f.node.Name = "node-a"
	f.observed = fc.Now().Add(time.Second)
	p.refresh(context.Background())
	require.Equal(t, "A", metricTagsToMap(p.snapshot())["node_scenario"])
	f.observed = time.Time{}
	p.refresh(context.Background())
	require.Equal(t, "A", metricTagsToMap(p.snapshot())["node_scenario"])
	f.node = nil
	p.refresh(context.Background())
	require.Equal(t, "A", metricTagsToMap(p.snapshot())["node_scenario"])
}

func TestNodeMetricTagsCancelBlockedFetchAndNoIOOnRead(t *testing.T) {
	t.Parallel()
	p, f, _ := scenarioProvider(t)
	f.blocking = true
	f.called = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	<-f.called
	// No fetcher lock or network wait is held by the metric reader.
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("metadata loop did not stop")
	}
}

type opaqueScenarioFetcher struct{}

func (opaqueScenarioFetcher) Run(context.Context) {}
func (opaqueScenarioFetcher) GetNode(context.Context) (*v1.Node, error) {
	panic("opaque fetch must not be used for fresh metrics")
}

func TestNodeMetricTagsDisabledAndOpaqueFetcher(t *testing.T) {
	t.Parallel()
	disabled, err := newNodeMetricTags(&evictionconfig.GenericEvictionConfiguration{}, nil, "")
	require.NoError(t, err)
	require.Nil(t, disabled)
	require.Nil(t, disabled.snapshot())
	disabled.Run(context.Background())
	p, _, _ := scenarioProvider(t)
	p.fetcher = opaqueScenarioFetcher{}
	p.refresh(context.Background())
	require.Equal(t, "unknown", metricTagsToMap(p.snapshot())["node_scenario"])
}

func TestNodeMetricTagsPeriodicRefresh(t *testing.T) {
	t.Parallel()
	p, f, fc := scenarioProvider(t)
	f.called = make(chan struct{}, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	<-f.called
	// Wait for publication before replacing the test source; the timestamp is
	// unchanged on this second fetch, exactly as for a cache hit.
	deadline := time.After(time.Second)
	for metricTagsToMap(p.snapshot())["node_scenario"] != "A" {
		select {
		case <-deadline:
			t.Fatal("initial snapshot not published")
		default:
		}
	}
	fc.Step(p.period)
	select {
	case <-f.called:
	case <-time.After(time.Second):
		t.Fatal("periodic refresh not triggered")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("periodic refresh did not stop")
	}
}

func TestEvictionManagerConstructsNodeMetricProvider(t *testing.T) {
	t.Parallel()
	conf := makeConf()
	conf.NodeName = "node-a"
	conf.NodeMetricLabels = map[string]string{"scenario": "node_scenario"}
	conf.NodeMetricRefreshPeriod = 5 * time.Second
	conf.NodeMetricMaxAge = 30 * time.Second
	conf.NodeMetricFetchTimeout = time.Second
	meta := makeMetaServer()
	meta.NodeFetcher = &scenarioSnapshotFetcher{}
	mgr, err := NewEvictionManager(&client.GenericClientSet{}, nil, meta, metrics.DummyMetrics{}, conf)
	require.NoError(t, err)
	require.NotNil(t, mgr.nodeMetricTags)
	require.Equal(t, "unknown", metricTagsToMap(mgr.nodeMetricTags.snapshot())["node_scenario"])
}

func TestNodeMetricTagsConcurrentSnapshots(t *testing.T) {
	t.Parallel()
	p, _, _ := scenarioProvider(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				p.refresh(context.Background())
				_ = p.snapshot()
			}
		}()
	}
	wg.Wait()
}

type scenarioMetric struct {
	key  string
	tags map[string]string
}
type scenarioEmitter struct {
	metrics.DummyMetrics
	records []scenarioMetric
}

func (e *scenarioEmitter) StoreInt64(k string, _ int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	e.records = append(e.records, scenarioMetric{k, metricTagsToMap(tags)})
	return nil
}

func (e *scenarioEmitter) StoreFloat64(string, float64, metrics.MetricTypeName, ...metrics.MetricTag) error {
	return nil
}

type scenarioChangingPlugin struct {
	plugin.DummyEvictionPlugin
	provider *nodeMetricTags
	fetcher  *scenarioSnapshotFetcher
	clock    *clocktesting.FakeClock
	pod      *v1.Pod
}

func (p scenarioChangingPlugin) GetEvictPods(context.Context, *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	p.clock.Step(time.Second)
	p.fetcher.observed = p.clock.Now()
	p.fetcher.node.Labels["scenario"] = "B"
	p.provider.refresh(context.Background())
	return &pluginapi.GetEvictPodsResponse{EvictPods: []*pluginapi.EvictPod{{Pod: p.pod.DeepCopy(), ForceEvict: true}}}, nil
}

func TestVictimNodeMetricBatchFrozenThroughSync(t *testing.T) {
	t.Parallel()
	p, f, fc := scenarioProvider(t)
	p.refresh(context.Background())
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "ns", UID: "victim"}, Status: v1.PodStatus{Phase: v1.PodRunning}}
	conf := config.NewConfiguration()
	emitter := &scenarioEmitter{}
	ep := scenarioChangingPlugin{provider: p, fetcher: f, clock: fc, pod: pod}
	mgr := &EvictionManger{conf: conf, emitter: emitter, nodeMetricTags: p, metaGetter: &metaserver.MetaServer{MetaAgent: &metaagent.MetaAgent{PodFetcher: &metapod.PodFetcherStub{PodList: []*v1.Pod{pod}}}}, endpoints: map[string]endpointpkg.Endpoint{"test": ep}, clock: fc, killStrategy: rule.NewEvictionStrategyImpl(conf), killQueue: rule.NewFIFOEvictionQueue(3), podKiller: podkiller.DummyPodKiller{}, recordManager: &record.DummyEvictionRecordManager{}}
	mgr.sync(context.Background())
	count := 0
	for _, r := range emitter.records {
		if r.key == MetricsNameVictimPodCNT {
			require.Equal(t, "A", r.tags["node_scenario"])
			count++
		} else {
			require.NotContains(t, r.tags, "node_scenario")
		}
	}
	require.Equal(t, 2, count)
	require.Equal(t, "B", metricTagsToMap(p.snapshot())["node_scenario"])
	emitter.records = nil
	conf.GetDynamicConfiguration().DryRun = []string{"test"}
	mgr.sync(context.Background())
	count = 0
	for _, r := range emitter.records {
		if r.key == MetricsNameDryRunVictimPodCNT {
			require.Equal(t, "B", r.tags["node_scenario"])
			count++
		}
	}
	require.Equal(t, 1, count)
}

func TestVictimNodeMetricAllDryRunPaths(t *testing.T) {
	t.Parallel()
	conf := config.NewConfiguration()
	e := &scenarioEmitter{}
	tags := []metrics.MetricTag{{Key: "node_scenario", Val: "A"}}
	c := newEvictionRespCollector(nil, conf, e, tags...)
	tags[0].Val = "B"
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: "ns"}}
	c.collectEvictPods([]string{"test"}, "test", &pluginapi.GetEvictPodsResponse{EvictPods: []*pluginapi.EvictPod{{Pod: pod}}})
	threshold := &pluginapi.ThresholdMetResponse{}
	resp := &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{pod}}
	c.collectTopSoftEvictionPods([]string{"test"}, "test", threshold, resp)
	c.collectTopEvictionPods([]string{"test"}, "test", threshold, resp)
	require.Len(t, e.records, 3)
	for _, r := range e.records {
		require.Equal(t, MetricsNameDryRunVictimPodCNT, r.key)
		require.Equal(t, "A", r.tags["node_scenario"])
	}
	require.Empty(t, c.getForceEvictPods())
	require.Empty(t, c.getSoftEvictPods())
	e.records = nil
	metricsPodToEvict(e, nil, "test", pod, false, sets.NewString(), sets.NewString())
	require.NotContains(t, e.records[0].tags, "node_scenario")
}
