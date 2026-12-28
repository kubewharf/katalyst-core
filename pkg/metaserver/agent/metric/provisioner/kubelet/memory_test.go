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

package kubelet

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

func memorySummary() *statsapi.Summary {
	a, w, nodeAvailable, nodeWorking := uint64(4), uint64(96), uint64(14), uint64(96)
	return &statsapi.Summary{Node: statsapi.NodeStats{
		NodeName: "test-node", StartTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		Memory:           &statsapi.MemoryStats{AvailableBytes: &nodeAvailable, WorkingSetBytes: &nodeWorking},
		SystemContainers: []statsapi.ContainerStats{{Name: "pods", Memory: &statsapi.MemoryStats{Time: metav1.Now(), AvailableBytes: &a, WorkingSetBytes: &w}}},
	}}
}

func TestSummaryCollectionDoesNotFetchKubeletConfig(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		if r.URL.Path != "/stats/summary" {
			http.Error(w, "configz unavailable", http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(memorySummary())
	}))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{
		KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary", KubeletConfigEndpoint: "configz",
	}}
	store := utilmetric.NewMetricStore()
	p := NewKubeletSummaryProvisioner(base, metaserver.NewAgentConfiguration().MetricConfiguration, metrics.DummyMetrics{}, nil, store, nil)
	p.Run(context.Background())
	require.Equal(t, "/stats/summary", <-requests)
	require.Empty(t, requests)
	snapshot := store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
	require.Equal(t, int64(4), snapshot.AvailableBytes)
	require.Equal(t, int64(100), snapshot.CapacityBytes)
	require.Equal(t, int64(110), snapshot.NodeCapacityBytes)
}

func TestKubeletMemorySnapshotValidation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		mutate func(*statsapi.Summary)
		valid  bool
	}{
		{"valid", func(*statsapi.Summary) {}, true},
		{"identity mismatch", func(s *statsapi.Summary) { s.Node.NodeName = "other" }, false},
		{"missing memory", func(s *statsapi.Summary) { s.Node.SystemContainers[0].Memory = nil }, false},
		{"missing available", func(s *statsapi.Summary) { s.Node.SystemContainers[0].Memory.AvailableBytes = nil }, false},
		{"missing working", func(s *statsapi.Summary) { s.Node.SystemContainers[0].Memory.WorkingSetBytes = nil }, false},
		{"duplicate pods", func(s *statsapi.Summary) {
			s.Node.SystemContainers = append(s.Node.SystemContainers, s.Node.SystemContainers[0])
		}, false},
		{"missing pods", func(s *statsapi.Summary) { s.Node.SystemContainers[0].Name = "kubelet" }, false},
		{"zero time", func(s *statsapi.Summary) { s.Node.SystemContainers[0].Memory.Time = metav1.Time{} }, false},
		{"overflow", func(s *statsapi.Summary) { *s.Node.SystemContainers[0].Memory.AvailableBytes = math.MaxInt64 }, false},
		{"zero available", func(s *statsapi.Summary) { *s.Node.SystemContainers[0].Memory.AvailableBytes = 0 }, true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			input := memorySummary()
			tt.mutate(input)
			s, err := newMemoryPressureSnapshot(input, "test-node")
			require.Equal(t, tt.valid, err == nil)
			require.Equal(t, tt.valid, s != nil)
		})
	}
}

func TestKubeletMemoryOptionalNodeCapacity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		mutate func(*statsapi.Summary)
		want   int64
	}{
		{"valid", func(*statsapi.Summary) {}, 110},
		{"missing", func(s *statsapi.Summary) { s.Node.Memory = nil }, 0},
		{"missing available", func(s *statsapi.Summary) { s.Node.Memory.AvailableBytes = nil }, 0},
		{"missing working", func(s *statsapi.Summary) { s.Node.Memory.WorkingSetBytes = nil }, 0},
		{"overflow", func(s *statsapi.Summary) { *s.Node.Memory.AvailableBytes = math.MaxUint64 }, 0},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			input := memorySummary()
			tt.mutate(input)
			snapshot, err := newMemoryPressureSnapshot(input, "test-node")
			require.NoError(t, err)
			require.Equal(t, int64(4), snapshot.AvailableBytes)
			require.Equal(t, tt.want, snapshot.NodeCapacityBytes)
		})
	}
}

func TestKubeletMemoryCollectionCancellation(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done() }))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary"}}
	store := utilmetric.NewMetricStore()
	last := &MemoryPressureSnapshot{SampleTime: time.Now(), AvailableBytes: 4}
	store.SetByStringIndex(MemoryPressureSnapshotKey, last)
	p := NewKubeletSummaryProvisioner(base, metaserver.NewAgentConfiguration().MetricConfiguration, metrics.DummyMetrics{}, nil, store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ignored cancellation")
	}
	require.Equal(t, last, store.GetByStringIndex(MemoryPressureSnapshotKey))
}

func TestKubeletMemoryProvisionerHTTPAndFailure(t *testing.T) {
	t.Parallel()
	input := memorySummary()
	failSummary := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failSummary {
			http.Error(w, "failed", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(input)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary"}}
	store := utilmetric.NewMetricStore()
	p := NewKubeletSummaryProvisioner(base, metaserver.NewAgentConfiguration().MetricConfiguration, metrics.DummyMetrics{}, nil, store, nil).(*KubeletSummaryProvisioner)
	p.Run(context.Background())
	s := store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
	s.AvailableBytes = 99
	s = store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
	require.Equal(t, int64(4), s.AvailableBytes)
	p.Run(context.Background())
	require.Equal(t, s.SampleTime, store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot).SampleTime)
	input.Node.SystemContainers[0].Memory.Time = metav1.NewTime(input.Node.SystemContainers[0].Memory.Time.Add(time.Second))
	p.Run(context.Background())
	s = store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
	require.Equal(t, input.Node.SystemContainers[0].Memory.Time.Unix(), s.SampleTime.Unix())
	// Invalid memory must not suppress the existing FS collection path.
	fsAvailable := uint64(42)
	input.Node.Fs = &statsapi.FsStats{Time: metav1.Now(), AvailableBytes: &fsAvailable}
	input.Node.SystemContainers[0].Memory = nil
	p.summaryFull = true
	p.Run(context.Background())
	require.Equal(t, s, store.GetByStringIndex(MemoryPressureSnapshotKey))
	fs, err := store.GetNodeMetric(consts.MetricsNodeFsAvailable)
	require.NoError(t, err)
	require.Equal(t, float64(42), fs.Value)
	failSummary = true
	p.Run(context.Background())
	require.Equal(t, s, store.GetByStringIndex(MemoryPressureSnapshotKey))
	emptyStore := utilmetric.NewMetricStore()
	empty := NewKubeletSummaryProvisioner(base, metaserver.NewAgentConfiguration().MetricConfiguration, metrics.DummyMetrics{}, nil, emptyStore, nil)
	empty.Run(context.Background())
	require.Nil(t, emptyStore.GetByStringIndex(MemoryPressureSnapshotKey))
	failSummary = false
	p.Run(context.Background())
	require.Equal(t, s, store.GetByStringIndex(MemoryPressureSnapshotKey))
}
