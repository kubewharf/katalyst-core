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
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	metaconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/kubeletconfig"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	kubeletmetric "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/kubelet"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func kubeletTestPlugin() (*SystemPressureEvictionPlugin, *metric.FakeMetricsFetcher) {
	mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{}).(*metric.FakeMetricsFetcher)
	conf := dynamic.NewConfiguration()
	conf.EnableSystemLevelEviction = true
	conf.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory")
	conf.SystemReclaimedEvictionPolicy = exprPtr("disabled")
	dc := dynamic.NewDynamicAgentConfiguration()
	dc.SetDynamicConfiguration(conf)
	config := &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "10"}, EvictionHard: map[string]string{"memory.available": "5"}}
	return &SystemPressureEvictionPlugin{
		systemPressureEnv: systemPressureEnv{
			emitter:       metrics.DummyMetrics{},
			metaServer:    &metaserver.MetaServer{MetaAgent: &agent.MetaAgent{MetricsFetcher: mf, KubeletConfigFetcher: kubeletconfig.NewFakeKubeletConfigFetcher(*config)}},
			dynamicConfig: dc,
			syncPeriod:    10 * time.Second,
		},
		systemPressureSampleState: systemPressureSampleState{kubeletConfig: config},
		detectors:                 systemPressureDetectors(),
	}, mf
}

func kubeletTestSnapshot() *kubeletmetric.MemoryPressureSnapshot {
	return &kubeletmetric.MemoryPressureSnapshot{NodeStartTime: time.Now().Add(-time.Hour), SampleTime: time.Now(), AvailableBytes: 4, CapacityBytes: 100, NodeCapacityBytes: 110}
}

func TestKubeletMemoryHTTPToSystemThreshold(t *testing.T) {
	t.Parallel()
	available, working, nodeAvailable := uint64(4), uint64(96), uint64(14)
	summary := &statsapi.Summary{Node: statsapi.NodeStats{NodeName: "test-node", StartTime: metav1.NewTime(time.Now().Add(-time.Hour)), Memory: &statsapi.MemoryStats{AvailableBytes: &nodeAvailable, WorkingSetBytes: &working}, SystemContainers: []statsapi.ContainerStats{{Name: "pods", Memory: &statsapi.MemoryStats{Time: metav1.Now(), AvailableBytes: &available, WorkingSetBytes: &working}}}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stats/summary" {
			json.NewEncoder(w).Encode(summary)
			return
		}
		fmt.Fprint(w, `{"kubeletconfig":{"systemReserved":{"memory":"10"},"evictionHard":{"memory.available":"1"},"enforceNodeAllocatable":["pods"]}}`)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary", KubeletConfigEndpoint: "configz"}}
	conf := &metaconfig.MetricConfiguration{MetricProvisions: []string{metaconfig.MetricProvisionerKubelet}, DefaultInterval: time.Hour, KubeletMetricConfiguration: &metaconfig.KubeletMetricConfiguration{}}
	p, _ := kubeletTestPlugin()
	// Reserve translation is interpreted by the strategy, not collection.
	initialReserve := resource.MustParse("20")
	p.dynamicConfig.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride = &initialReserve
	p.metaServer.MetaAgent.PodFetcher = &pod.PodFetcherStub{}
	p.metaServer.MetaAgent.KubeletConfigFetcher = kubeletconfig.NewKubeletConfigFetcher(base, metrics.DummyMetrics{})
	mf := metric.NewMetricsFetcher(base, conf, metrics.DummyMetrics{}, p.metaServer.MetaAgent, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mf.Run(ctx)
	p.metaServer.MetricsFetcher = mf
	snap := mf.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey).(*kubeletmetric.MemoryPressureSnapshot)
	require.Equal(t, int64(110), snap.NodeCapacityBytes)
	// With unchanged hard threshold, larger target system reservation hits.
	custom := syntax.DeepCopy(p.dynamicConfig.GetDynamicConfiguration()).(*dynamic.Configuration)
	q := resource.MustParse("20")
	custom.SystemKubeletMemoryReserveOverride = &q
	p.dynamicConfig.SetDynamicConfiguration(custom)
	p.detectSystemPressures(context.Background())
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
	next := syntax.DeepCopy(custom).(*dynamic.Configuration)
	next.SystemKubeletMemoryReserveOverride = nil
	p.dynamicConfig.SetDynamicConfiguration(next)
	p.detectSystemPressures(context.Background())
	resp, err = p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}

type kubeletMemoryRawMetrics struct {
	metrics.DummyMetrics
	values map[string]int64
}

func TestKubeletMemoryMetricStringContract(t *testing.T) {
	t.Parallel()
	require.Equal(t, "system_kubelet_memory_sample_age_seconds", metricsNameSystemKubeletMemorySampleAge)
	require.Equal(t, "system_kubelet_memory_state", metricsNameSystemKubeletMemoryState)
	require.Equal(t, "system_kubelet_memory_raw", metricsNameSystemKubeletMemoryRaw)
	require.Equal(t, "system_pressure_sample_error_count", metricsNameSystemPressureSampleError)
	require.Equal(t, "state", metricsTagKeyState)
	require.Equal(t, "reserve_source", metricsTagKeyReserveSource)
	require.Equal(t, "threshold_source", metricsTagKeyThresholdSource)
	require.Equal(t, "error_class", metricsTagKeyErrorClass)
	require.Equal(t, []string{"valid", "unavailable", "disabled"}, []string{kubeletMemoryStateValid, kubeletMemoryStateUnavailable, kubeletMemoryStateDisabled})
	require.Equal(t, []string{"kubelet", "custom"}, []string{kubeletMemorySourceKubelet, kubeletMemorySourceCustom})
	require.Equal(t, []string{"full_eviction", "error", "stale"}, []string{metricsTagValueSignalFullEviction, metricsTagValueSignalError, metricsTagValueSignalStale})
	require.Equal(t, []string{"available_bytes", "capacity_bytes", "effective_reserve_bytes", "effective_threshold_bytes", "available_minus_threshold_bytes"},
		[]string{metricsTagValueKubeletAvailableBytes, metricsTagValueKubeletCapacityBytes, metricsTagValueKubeletEffectiveReserveBytes, metricsTagValueKubeletEffectiveThresholdBytes, metricsTagValueKubeletAvailableMinusThresholdBytes})
}

func TestKubeletMemoryConfiguredSampleAgeBound(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	p.kubeletMemorySampleMaxAge = 45 * time.Second
	snapshot := kubeletTestSnapshot()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, snapshot)
	now := snapshot.SampleTime.Add(45 * time.Second)
	obs, err := p.kubeletMemoryObservation(p.dynamicConfig.GetDynamicConfiguration(), now)
	require.NoError(t, err)
	require.NotNil(t, obs)
	obs, err = p.kubeletMemoryObservation(p.dynamicConfig.GetDynamicConfiguration(), now.Add(time.Nanosecond))
	require.ErrorIs(t, err, errKubeletMemoryStale)
	require.Nil(t, obs)
	old := *snapshot
	old.SampleTime = time.Now().Add(-46 * time.Second)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &old)
	emitter := &systemSampleMetrics{samples: make(map[string]int64)}
	p.emitter = emitter
	p.detectSystemPressures(context.Background())
	require.Equal(t, int64(1), emitter.samples["kubelet-allocatable-memory/stale"])
	require.Zero(t, emitter.samples["kubelet-allocatable-memory/error"])
	require.False(t, p.evictionTriggered)
	require.False(t, p.reclaimedEvictionTriggered)
	require.Nil(t, p.kubeletDecision)
}

func TestKubeletMemoryCollectionFailureRetainsSampleUntilExpiry(t *testing.T) {
	t.Parallel()
	available, working := uint64(4), uint64(96)
	summary := &statsapi.Summary{Node: statsapi.NodeStats{
		NodeName: "test-node", StartTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		SystemContainers: []statsapi.ContainerStats{{Name: "pods", Memory: &statsapi.MemoryStats{
			Time: metav1.Now(), AvailableBytes: &available, WorkingSetBytes: &working,
		}}},
	}}
	failSummary := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failSummary {
			http.Error(w, "failed", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(summary)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{
		KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary",
	}}
	p, mf := kubeletTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	conf.SystemKubeletMemoryHardThresholdOverride = exprPtr("5")
	store := utilmetric.NewMetricStore()
	provisioner := kubeletmetric.NewKubeletSummaryProvisioner(base, metaconfig.NewAgentConfiguration().MetricConfiguration,
		metrics.DummyMetrics{}, nil, store, nil).(*kubeletmetric.KubeletSummaryProvisioner)
	provisioner.Run(context.Background())
	sample := store.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey).(*kubeletmetric.MemoryPressureSnapshot)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, sample)
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered)

	failSummary = true
	provisioner.Run(context.Background())
	require.Equal(t, sample, store.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey))
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, store.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey))
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered)
	require.Equal(t, sample.SampleTime, p.kubeletDecision.SampleTime)
	expiry := sample.SampleTime.Add(time.Duration(syncTolerationTurns) * p.syncPeriod)
	require.True(t, p.kubeletMemoryDecisionIsFresh(conf, expiry, &pressureForecast{}))
	require.False(t, p.kubeletMemoryDecisionIsFresh(conf, expiry.Add(time.Nanosecond), &pressureForecast{}))
	// Shorten the lifetime to exercise re-detection after expiry without sleeping.
	p.syncPeriod = time.Nanosecond
	p.detectSystemPressures(context.Background())
	require.False(t, p.evictionTriggered)
	require.Nil(t, p.kubeletDecision)
	require.Equal(t, sample, store.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey))
}

func (m *kubeletMemoryRawMetrics) StoreInt64(name string, value int64, _ metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	if name == metricsNameSystemKubeletMemoryRaw {
		for _, tag := range tags {
			if tag.Key == metricsTagKeyMetricName {
				m.values[tag.Val] = value
			}
		}
	}
	return nil
}

func TestKubeletMemoryCustomReserveBytePrecision(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	q := resource.MustParse("11") // Deliberately not page-aligned.
	conf.SystemKubeletMemoryReserveOverride = &q
	s := kubeletTestSnapshot()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	obs, err := p.kubeletMemoryObservation(conf, time.Now())
	require.NoError(t, err)
	require.Equal(t, int64(11), obs.Reserve)
	require.Equal(t, int64(99), obs.Capacity)
	require.Equal(t, int64(3), obs.Available)
	s.AvailableBytes = 6 // Target available equals the hard threshold.
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	result, err := p.detectors[0].collect(context.Background(), p, conf)
	require.NoError(t, err)
	require.False(t, result.fullEviction)
	s.AvailableBytes--
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	result, err = p.detectors[0].collect(context.Background(), p, conf)
	require.NoError(t, err)
	require.True(t, result.fullEviction)
}

func TestKubeletMemoryBudgetValidationHTTP(t *testing.T) {
	t.Parallel()
	nodeCapacity := uint64(16 * 1024 * 1024 * 1024)
	budget := nodeCapacity - 1000000000
	pageSize := uint64(os.Getpagesize())
	rounded := budget - budget%pageSize
	for _, tt := range []struct {
		name      string
		capacity  uint64
		reserve   string
		wantError bool
	}{
		{"follow drift", rounded - 2*pageSize, "", false},
		{"custom rounded", rounded, "1000000001", false},
		{"custom rounded up", rounded + pageSize, "1000000001", false},
		{"custom drift", rounded - 2*pageSize, "1000000001", true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			available := uint64(10 * 1024 * 1024)
			working := tt.capacity - available
			nodeWorking := uint64(1024 * 1024 * 1024)
			nodeAvailable := nodeCapacity - nodeWorking
			summary := &statsapi.Summary{Node: statsapi.NodeStats{NodeName: "test-node", StartTime: metav1.NewTime(time.Now().Add(-time.Hour)), Memory: &statsapi.MemoryStats{AvailableBytes: &nodeAvailable, WorkingSetBytes: &nodeWorking}, SystemContainers: []statsapi.ContainerStats{{Name: "pods", Memory: &statsapi.MemoryStats{Time: metav1.Now(), AvailableBytes: &available, WorkingSetBytes: &working}}}}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/stats/summary" {
					json.NewEncoder(w).Encode(summary)
					return
				}
				fmt.Fprint(w, `{"kubeletconfig":{"systemReserved":{"memory":"1G"},"evictionHard":{"memory.available":"100Mi"},"enforceNodeAllocatable":["pods"]}}`)
			}))
			defer server.Close()
			base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary", KubeletConfigEndpoint: "configz"}}
			p, _ := kubeletTestPlugin()
			conf := p.dynamicConfig.GetDynamicConfiguration()
			if tt.reserve != "" {
				q := resource.MustParse(tt.reserve)
				conf.SystemKubeletMemoryReserveOverride = &q
			}
			p.metaServer.KubeletConfigFetcher = kubeletconfig.NewKubeletConfigFetcher(base, metrics.DummyMetrics{})
			store := utilmetric.NewMetricStore()
			provisioner := kubeletmetric.NewKubeletSummaryProvisioner(base, metaconfig.NewAgentConfiguration().MetricConfiguration,
				metrics.DummyMetrics{}, nil, store, nil).(*kubeletmetric.KubeletSummaryProvisioner)
			provisioner.Run(context.Background())
			mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{}).(*metric.FakeMetricsFetcher)
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, store.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey))
			p.metaServer.MetricsFetcher = mf
			p.kubeletConfig, p.kubeletConfigError = p.prepareKubeletMemoryConfig(context.Background(), conf)
			obs, err := p.kubeletMemoryObservation(conf, time.Now())
			require.Equal(t, tt.wantError, err != nil)
			if !tt.wantError {
				wantAvailable, wantCapacity := int64(available), int64(tt.capacity)
				if tt.reserve != "" {
					wantAvailable--
					wantCapacity--
					require.Equal(t, int64(1000000001), obs.Reserve)
				}
				require.Equal(t, wantAvailable, obs.Available)
				require.Equal(t, wantCapacity, obs.Capacity)
			}
		})
	}
}

func TestKubeletMemoryAvailableMinusThresholdMetric(t *testing.T) {
	t.Parallel()
	for _, a := range []int64{21, 20, 14} {
		a := a
		t.Run(fmt.Sprint(a), func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			emitter := &kubeletMemoryRawMetrics{values: map[string]int64{}}
			p.emitter = emitter
			c := p.dynamicConfig.GetDynamicConfiguration()
			q := resource.MustParse("20")
			c.SystemKubeletMemoryReserveOverride = &q
			c.SystemKubeletMemoryHardThresholdOverride = exprPtr("10")
			s := kubeletTestSnapshot()
			s.AvailableBytes = a
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			result, err := p.detectors[0].collect(context.Background(), p, c)
			require.NoError(t, err)
			require.Equal(t, map[string]int64{"available_bytes": a - 10, "capacity_bytes": 90, "effective_reserve_bytes": 20, "effective_threshold_bytes": 10, "available_minus_threshold_bytes": a - 20}, emitter.values)
			require.Equal(t, a < 20, result.fullEviction)
		})
	}
}

func TestKubeletMemoryReserveDecisions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, reserve, hard, kubeletHard string
		a                                int64
		noConfig                         bool
		want, bad                        bool
	}{
		{name: "follow", a: 4, kubeletHard: "5", want: true},
		{name: "larger system budget", a: 4, reserve: "20", kubeletHard: "1", want: true},
		{name: "zero reserve not disabled", a: 0, reserve: "0", kubeletHard: "15", want: true},
		{name: "zero reserve expands budget", a: 0, reserve: "0", kubeletHard: "5"},
		{name: "strict equal", a: 5, kubeletHard: "5"},
		{name: "absolute override", a: 5, hard: "6", kubeletHard: "1", want: true},
		{name: "percentage target capacity", a: 20, reserve: "20", hard: "20%", kubeletHard: "1", want: true},
		{name: "percentage reduced target", a: 25, reserve: "20", hard: "15%", kubeletHard: "1"},
		{name: "ignored override", a: 0, hard: "0%", kubeletHard: "5"},
		{name: "ignored 100 percent", a: 0, hard: "100%", kubeletHard: "5"},
		{name: "absolute zero invalid", a: 0, hard: "0Gi", bad: true},
		{name: "negative threshold", a: 4, hard: "-1", bad: true},
		{name: "invalid threshold", a: 4, hard: "NaN%", bad: true},
		{name: "negative reserve", a: 4, reserve: "-1", bad: true},
		{name: "reserve overflow", a: 4, reserve: "9223372036854775808", bad: true},
		{name: "no target capacity", a: 4, reserve: "110", kubeletHard: "5", bad: true},
		{name: "threshold outside capacity", a: 4, hard: "100", bad: true},
		{name: "follow with unverified budget", a: 4, kubeletHard: "5", noConfig: true, want: true},
		{name: "custom threshold with unverified budget", a: 4, hard: "5", noConfig: true, want: true},
		{name: "both overrides still require config", a: 4, reserve: "20", hard: "5", noConfig: true, bad: true},
		{name: "override missing hard", a: 4, hard: "5", want: true},
		{name: "follow missing hard", a: 4, bad: true},
		{name: "follow ignored", a: 0, kubeletHard: "0%"},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			c := p.dynamicConfig.GetDynamicConfiguration()
			if tt.reserve != "" {
				q := resource.MustParse(tt.reserve)
				c.SystemKubeletMemoryReserveOverride = &q
			}
			if tt.hard != "" {
				c.SystemKubeletMemoryHardThresholdOverride = &tt.hard
			}
			s := kubeletTestSnapshot()
			s.AvailableBytes = tt.a
			p.kubeletConfig = &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "10"}}
			if tt.kubeletHard != "" {
				p.kubeletConfig.EvictionHard = map[string]string{"memory.available": tt.kubeletHard}
			}
			if tt.noConfig {
				s.NodeCapacityBytes = 0
			}
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			got, err := p.detectors[0].collect(context.Background(), p, c)
			require.Equal(t, tt.bad, err != nil)
			require.Equal(t, tt.want, got.fullEviction)
			require.Equal(t, tt.want, got.reclaimedEviction)
		})
	}
	// Absolute thresholds retain exact one-byte comparisons above 2^53.
	p, mf := kubeletTestPlugin()
	s := kubeletTestSnapshot()
	s.CapacityBytes = math.MaxInt64
	s.NodeCapacityBytes = math.MaxInt64
	s.AvailableBytes = 1 << 54
	p.kubeletConfig = &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "18014398509481985"}}
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	got, err := p.detectors[0].collect(context.Background(), p, p.dynamicConfig.GetDynamicConfiguration())
	require.NoError(t, err)
	require.True(t, got.fullEviction)
	// A valid config cannot introduce signed overflow when translating budgets.
	q := resource.MustParse("0")
	p.dynamicConfig.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride = &q
	p.kubeletConfig.SystemReserved = map[string]string{"memory": "1"}
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	_, err = p.detectors[0].collect(context.Background(), p, p.dynamicConfig.GetDynamicConfiguration())
	require.Error(t, err)
}

func TestKubeletMemoryLowerKubeletReservationPreservesTargetBudget(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()
	reserve := resource.MustParse("20")
	conf.SystemKubeletMemoryReserveOverride = &reserve
	conf.SystemKubeletMemoryHardThresholdOverride = exprPtr("20%")
	first := kubeletTestSnapshot()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, first)
	before, err := p.kubeletMemoryObservation(conf, time.Now())
	require.NoError(t, err)
	// Same Pod usage, but kubelet systemReserved falls from 10 to 1.
	next := *first
	p.kubeletConfig = &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "1"}}
	next.CapacityBytes = 109
	next.AvailableBytes = 13
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
	after, err := p.kubeletMemoryObservation(conf, time.Now())
	require.NoError(t, err)
	require.Equal(t, before.Available, after.Available)
	require.Equal(t, before.Capacity, after.Capacity)
	require.Equal(t, before.Threshold, after.Threshold)
	require.Equal(t, int64(90), after.Capacity)
	require.Equal(t, int64(-6), after.Available)
}

func TestKubeletMemoryDynamicOverridesAndRemoval(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	publish := func(reserve, hard string) {
		previous := p.dynamicConfig.GetDynamicConfiguration()
		next := syntax.DeepCopy(previous).(*dynamic.Configuration)
		next.SystemKubeletMemoryReserveOverride = nil
		next.SystemKubeletMemoryHardThresholdOverride = nil
		if reserve != "" {
			q := resource.MustParse(reserve)
			next.SystemKubeletMemoryReserveOverride = &q
		}
		if hard != "" {
			next.SystemKubeletMemoryHardThresholdOverride = exprPtr(hard)
		}
		require.True(t, systemDetectionConfigChanged(previous, next))
		p.dynamicConfig.SetDynamicConfiguration(next)
		// Configuration changes cannot consume the preceding decision.
		response, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, response.MetType)
		p.detectSystemPressures(context.Background())
	}
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered)
	publish("0", "")
	require.False(t, p.evictionTriggered, "zero target reserve expands Pod budget, not disabled")
	publish("0", "15")
	require.True(t, p.evictionTriggered, "threshold override is dynamically adopted")
	publish("", "15")
	require.True(t, p.evictionTriggered)
	obs, err := p.kubeletMemoryObservation(p.dynamicConfig.GetDynamicConfiguration(), time.Now())
	require.NoError(t, err)
	require.Equal(t, int64(-1), obs.Reserve, "following actual budget does not request reservation metadata")
	publish("", "")
	require.True(t, p.evictionTriggered)
	obs, err = p.kubeletMemoryObservation(p.dynamicConfig.GetDynamicConfiguration(), time.Now())
	require.NoError(t, err)
	require.Equal(t, "kubelet", obs.ReserveSource)
	require.Equal(t, "kubelet", obs.ThresholdSource)
	require.Equal(t, int64(5), obs.Threshold)
	publish("", "0%")
	require.False(t, p.evictionTriggered)
}

func TestKubeletMemoryDecisionValidationIsReadOnly(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"missing decision", "refresh", "reserve lost", "recovered", "capacity", "missing snapshot"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			s := kubeletTestSnapshot()
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			p.detectSystemPressures(context.Background())
			next := *s
			next.SampleTime = time.Now()
			switch change {
			case "reserve lost":
				next.NodeCapacityBytes = 0
			case "recovered":
				next.AvailableBytes = 5
			case "capacity":
				next.CapacityBytes++
			}
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
			if change == "missing snapshot" {
				mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, nil)
			}
			if change == "missing decision" {
				p.kubeletDecision = nil
			}
			before := syntax.DeepCopy(p.kubeletDecision)
			generation, detectionTime := p.detectionGeneration, p.detectionTime
			full, reclaimed := p.evictionTriggered, p.reclaimedEvictionTriggered
			// Any attempted metric emission would panic; validation must only read.
			p.emitter = nil
			for i := 0; i < 2; i++ {
				valid := p.kubeletMemoryDecisionIsFresh(p.dynamicConfig.GetDynamicConfiguration(), time.Now(), &pressureForecast{})
				require.Equal(t, change == "refresh" || change == "reserve lost", valid)
				require.Equal(t, before, syntax.DeepCopy(p.kubeletDecision))
				require.Equal(t, generation, p.detectionGeneration)
				require.Equal(t, detectionTime, p.detectionTime)
				require.Equal(t, full, p.evictionTriggered)
				require.Equal(t, reclaimed, p.reclaimedEvictionTriggered)
			}
		})
	}
}

func TestKubeletMemoryFreshSampleRetainsPressure(t *testing.T) {
	t.Parallel()
	for _, available := range []int64{4, 3, 5, 6} {
		available := available
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			s := kubeletTestSnapshot()
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			p.detectSystemPressures(context.Background())
			require.True(t, p.evictionTriggered)
			generation := p.detectionGeneration
			next := *s
			next.SampleTime = time.Now()
			next.AvailableBytes = available
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			if available < 5 {
				require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
				require.Equal(t, generation, p.detectionGeneration)
			} else {
				require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
				require.Greater(t, p.detectionGeneration, generation)
			}
		})
	}
}

func TestKubeletMemoryFollowingReserveMetadata(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"lost", "changed", "recovered"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			s := kubeletTestSnapshot()
			if change == "recovered" {
				s.NodeCapacityBytes = 0
			}
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			p.detectSystemPressures(context.Background())
			generation := p.detectionGeneration
			next := *s
			next.SampleTime = time.Now()
			next.NodeCapacityBytes = 111
			if change == "lost" {
				next.NodeCapacityBytes = 0
			}
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
			require.Equal(t, generation, p.detectionGeneration)
		})
	}
}

func TestKubeletMemoryCustomReserveMetadataInvalidates(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"lost", "changed"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			reserve := resource.MustParse("20")
			p.dynamicConfig.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride = &reserve
			s := kubeletTestSnapshot()
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			p.detectSystemPressures(context.Background())
			generation := p.detectionGeneration
			next := *s
			next.SampleTime = time.Now()
			next.NodeCapacityBytes = 111
			if change == "lost" {
				next.NodeCapacityBytes = 0
			}
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
			resp, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
			require.Greater(t, p.detectionGeneration, generation)
		})
	}
}

func TestKubeletMemoryPolicyPublicationAndFreshness(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	s := kubeletTestSnapshot()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered)
	for _, mutate := range []func(*kubeletmetric.MemoryPressureSnapshot){
		func(s *kubeletmetric.MemoryPressureSnapshot) { s.CapacityBytes++ },
		func(s *kubeletmetric.MemoryPressureSnapshot) { s.NodeStartTime = s.NodeStartTime.Add(time.Second) },
		func(s *kubeletmetric.MemoryPressureSnapshot) { s.KubeletStartTime = time.Now().Add(-time.Minute) },
		func(s *kubeletmetric.MemoryPressureSnapshot) { s.PodCgroupStartTime = time.Now().Add(-time.Minute) },
		func(s *kubeletmetric.MemoryPressureSnapshot) { s.SampleTime = s.SampleTime.Add(-time.Minute) },
	} {
		mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
		p.detectSystemPressures(context.Background())
		require.True(t, p.detectionIsFresh())
		next := *s
		mutate(&next)
		mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
		resp, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
	}
	old := *s
	old.SampleTime = time.Now().Add(-time.Minute)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &old)
	p.detectSystemPressures(context.Background())
	require.False(t, p.evictionTriggered)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	p.detectSystemPressures(context.Background())
	next := syntax.DeepCopy(p.dynamicConfig.GetDynamicConfiguration()).(*dynamic.Configuration)
	next.SystemKubeletMemoryHardThresholdOverride = exprPtr("0%")
	p.dynamicConfig.SetDynamicConfiguration(next)
	resp, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}

func TestKubeletMemorySampleChangeDuringSelection(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"refresh", "pressure persists", "reserve lost", "reserve changed", "recovered", "capacity", "missing snapshot"} {
		change := change
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			p, err := makeSystemPressureEvictionPlugin(makeConf())
			require.NoError(t, err)
			c := p.dynamicConfig.GetDynamicConfiguration()
			c.SystemEvictionPolicy = exprPtr("disabled")
			c.SystemReclaimedEvictionPolicy = exprPtr("kubelet-allocatable-memory")
			p.metaServer.KubeletConfigFetcher = kubeletconfig.NewFakeKubeletConfigFetcher(native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}})
			mf := p.metaServer.MetricsFetcher.(*metric.FakeMetricsFetcher)
			s := kubeletTestSnapshot()
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
			p.detectSystemPressures(context.Background())
			p.evictionHelper.reclaimedPodFilter = func(*v1.Pod) (bool, error) {
				next := *s
				next.SampleTime = time.Now()
				switch change {
				case "pressure persists":
					next.AvailableBytes--
				case "recovered":
					next.AvailableBytes = 5
				case "capacity":
					next.CapacityBytes++
				case "missing snapshot":
					mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, nil)
					return true, nil
				}
				mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
				return true, nil
			}
			resp, err := p.GetTopEvictionPods(context.Background(), &pluginapi.GetTopEvictionPodsRequest{ActivePods: []*v1.Pod{psiPod("p")}, TopN: 1})
			require.NoError(t, err)
			if change == "refresh" || change == "pressure persists" || change == "reserve lost" || change == "reserve changed" {
				require.Len(t, resp.TargetPods, 1)
				require.False(t, p.lastEvictionTime.IsZero())
			} else {
				require.Empty(t, resp.TargetPods)
				require.True(t, p.lastEvictionTime.IsZero())
			}
		})
	}
}

func TestKubeletMemoryInvalidationPreservesOtherSources(t *testing.T) {
	t.Parallel()
	for _, op := range []string{" || ", " && "} {
		p, mf := kubeletTestPlugin()
		c := p.dynamicConfig.GetDynamicConfiguration()
		c.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory" + op + "system-watermark")
		c.SystemFreeMemoryThresholdMinimum = 10
		setWatermarkTestSample(p, 0, 100, 0)
		mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
		p.detectSystemPressures(context.Background())
		require.True(t, p.evictionTriggered)
		mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, nil)
		resp, err := p.ThresholdMet(context.Background(), nil)
		require.NoError(t, err)
		if op == " || " {
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, resp.MetType)
		} else {
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, resp.MetType)
		}
	}
}

func TestKubeletMemoryDefaultAndIndependentPolicies(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	c := p.dynamicConfig.GetDynamicConfiguration()
	s := kubeletTestSnapshot()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	c.SystemEvictionPolicy = exprPtr("disabled")
	c.SystemReclaimedEvictionPolicy = exprPtr("kubelet-allocatable-memory")
	p.detectSystemPressures(context.Background())
	require.False(t, p.evictionTriggered)
	require.True(t, p.reclaimedEvictionTriggered)
	c.SystemKubeletMemoryHardThresholdOverride = exprPtr("5")
	p.detectSystemPressures(context.Background())
	next := *s
	p.kubeletConfig = nil
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
	require.True(t, p.detectionIsFresh(), "custom threshold does not depend on kubelet hard threshold")
	q := resource.MustParse("20")
	c.SystemKubeletMemoryReserveOverride = &q
	p.detectSystemPressures(context.Background())
	next.NodeCapacityBytes = 0
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
	require.False(t, p.detectionIsFresh(), "custom reserve requires a verified actual system reservation")
	c.SystemEvictionPolicy = nil
	c.SystemReclaimedEvictionPolicy = nil
	require.NotContains(t, systemDetectionSources(c).UnsortedList(), "kubelet-allocatable-memory")
}

func TestKubeletMemoryFutureSkewToleranceAndSingleRead(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	conf := p.dynamicConfig.GetDynamicConfiguration()

	// +1s and +2s future skew are tolerated with sample age clamped to 0.
	baseNow := time.Now()
	for _, skew := range []time.Duration{time.Second, kubeletSampleFutureSkewTolerance} {
		snap := kubeletTestSnapshot()
		snap.SampleTime = baseNow.Add(skew)
		obs, err := p.kubeletMemoryObservationFromSnapshot(snap, conf, baseNow)
		require.NoError(t, err, "skew=%s", skew)
		require.NotNil(t, obs)
	}

	// Beyond tolerance (+3s) must still fail validation.
	snap := kubeletTestSnapshot()
	snap.SampleTime = baseNow.Add(kubeletSampleFutureSkewTolerance + time.Second)
	obs, err := p.kubeletMemoryObservationFromSnapshot(snap, conf, baseNow)
	require.Error(t, err)
	require.Nil(t, obs)

	// Single-read check: replacing the snapshot in fetcher after the first read
	// cannot cause detectKubeletMemoryPressure to validate a different snapshot.
	validSnap := kubeletTestSnapshot()
	validSnap.SampleTime = time.Now().Add(500 * time.Millisecond)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, validSnap)
	res, err := p.detectKubeletMemoryPressure(conf)
	require.NoError(t, err)
	require.True(t, res.fullEviction)
	require.NotNil(t, p.kubeletDecision)
	require.Equal(t, validSnap.SampleTime, p.kubeletDecision.SampleTime)
}
