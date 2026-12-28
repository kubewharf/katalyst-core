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
	"errors"
	"fmt"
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

func TestKubeletCollectionStringContract(t *testing.T) {
	t.Parallel()
	// Literal expectations protect externally queried names during refactoring.
	require.Equal(t, "kubelet_summary_request_duration_seconds", metricsNameKubeletSummaryRequestDuration)
	require.Equal(t, "kubelet_summary_request_count", metricsNameKubeletSummaryRequestCount)
	require.Equal(t, "kubelet_memory_sample_error_count", metricsNameKubeletMemorySampleError)
	require.Equal(t, "mode", metricsTagKeyMode)
	require.Equal(t, "error_class", metricsTagKeyErrorClass)
	require.Equal(t, "full", summaryModeFull)
	require.Equal(t, "cpu_and_memory", summaryModeCPUAndMemory)
}

func TestSummaryCollectionErrorClass(t *testing.T) {
	t.Parallel()
	require.Equal(t, "none", CollectionErrorClass(nil))
	require.Equal(t, "invalid", collectionErrorClassInvalid)
	require.Equal(t, "timeout", CollectionErrorClass(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)))
	require.Equal(t, "canceled", CollectionErrorClass(fmt.Errorf("wrapped: %w", context.Canceled)))
	require.Equal(t, "request", CollectionErrorClass(errors.New("HTTP 500")))
}

func TestSummaryCollectionRecoversOnNextRun(t *testing.T) {
	t.Parallel()
	for _, full := range []bool{false, true} {
		for _, failures := range []int{1, 2} {
			full, failures := full, failures
			t.Run(fmt.Sprintf("full=%v/failures=%d", full, failures), func(t *testing.T) {
				t.Parallel()
				first, recovered := memorySummary(), memorySummary()
				first.Node.SystemContainers[0].Memory.Time = metav1.NewTime(time.Now().Truncate(time.Second))
				recovered.Node.SystemContainers[0].Memory.Time = metav1.NewTime(first.Node.SystemContainers[0].Memory.Time.Add(time.Second))
				*recovered.Node.SystemContainers[0].Memory.AvailableBytes = 90
				*recovered.Node.SystemContainers[0].Memory.WorkingSetBytes = 10
				capacity, low, high := uint64(100), uint64(2), uint64(90)
				first.Node.Fs = &statsapi.FsStats{Time: first.Node.SystemContainers[0].Memory.Time, AvailableBytes: &low, CapacityBytes: &capacity}
				recovered.Node.Fs = &statsapi.FsStats{Time: recovered.Node.SystemContainers[0].Memory.Time, AvailableBytes: &high, CapacityBytes: &capacity}
				first.Node.Runtime = &statsapi.RuntimeStats{ImageFs: first.Node.Fs}
				recovered.Node.Runtime = &statsapi.RuntimeStats{ImageFs: recovered.Node.Fs}
				responses := make(chan *statsapi.Summary, failures+3)
				responses <- first
				for i := 0; i < failures; i++ {
					responses <- nil
				}
				responses <- recovered
				responses <- recovered
				requests := make(chan string, failures+3)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests <- r.URL.RawQuery
					if response := <-responses; response != nil {
						json.NewEncoder(w).Encode(response)
					} else {
						http.Error(w, "failed", http.StatusInternalServerError)
					}
				}))
				defer server.Close()
				base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{
					KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "/stats/summary",
				}}
				store := utilmetric.NewMetricStore()
				conf := metaserver.NewAgentConfiguration().MetricConfiguration
				conf.KubeletSummaryFull = full
				p := NewKubeletSummaryProvisioner(base, conf, metrics.DummyMetrics{}, nil, store, nil)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				p.Run(ctx)
				require.Empty(t, requests)
				p.Run(context.Background())
				last := store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
				for i := 0; i < failures; i++ {
					p.Run(context.Background())
					require.Len(t, requests, i+2)
					require.Equal(t, last, store.GetByStringIndex(MemoryPressureSnapshotKey))
				}
				// The scheduler's next Run must attempt recovery without a second delay.
				p.Run(context.Background())
				require.Len(t, requests, failures+2)
				snapshot := store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
				require.Equal(t, int64(90), snapshot.AvailableBytes)
				require.Equal(t, recovered.Node.SystemContainers[0].Memory.Time.Time, snapshot.SampleTime)
				for _, name := range []string{consts.MetricsNodeFsAvailable, consts.MetricsImageFsAvailable} {
					data, err := store.GetNodeMetric(name)
					if full {
						require.NoError(t, err)
						require.Equal(t, float64(90), data.Value)
					} else {
						require.Error(t, err)
					}
				}
				p.Run(context.Background())
				require.Len(t, requests, failures+3)
				require.Equal(t, snapshot, store.GetByStringIndex(MemoryPressureSnapshotKey))
				for len(requests) > 0 {
					query := <-requests
					if full {
						require.Empty(t, query)
					} else {
						require.Equal(t, "only_cpu_and_memory=true", query)
					}
				}
			})
		}
	}
}

func TestSummaryModeUsesOneRequestAndPreservesFilesystemCollection(t *testing.T) {
	t.Parallel()
	for _, full := range []bool{false, true} {
		full := full
		t.Run(fmt.Sprint(full), func(t *testing.T) {
			t.Parallel()
			requests := make(chan string, 1)
			input := memorySummary()
			available := uint64(42)
			fs := &statsapi.FsStats{Time: metav1.Now(), AvailableBytes: &available, UsedBytes: &available}
			input.Node.Fs = fs
			input.Node.Runtime = &statsapi.RuntimeStats{ImageFs: fs}
			input.Pods = []statsapi.PodStats{{
				PodRef:      statsapi.PodReference{UID: "pod"},
				VolumeStats: []statsapi.VolumeStats{{Name: "volume", FsStats: *fs}},
				Containers:  []statsapi.ContainerStats{{Name: "container", Rootfs: fs, Logs: fs}},
			}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.RawQuery
				// Include FS data in both responses to verify the configured consumer path.
				json.NewEncoder(w).Encode(input)
			}))
			defer server.Close()
			base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{
				KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "/stats/summary",
			}}
			store := utilmetric.NewMetricStore()
			conf := metaserver.NewAgentConfiguration().MetricConfiguration
			conf.KubeletSummaryFull = full
			p := NewKubeletSummaryProvisioner(base, conf, metrics.DummyMetrics{}, nil, store, nil)
			p.Run(context.Background())
			if full {
				require.Equal(t, "", <-requests)
			} else {
				require.Equal(t, "only_cpu_and_memory=true", <-requests)
			}
			require.Empty(t, requests)
			snapshot := store.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
			require.Equal(t, int64(4), snapshot.AvailableBytes)
			for _, name := range []string{consts.MetricsNodeFsAvailable, consts.MetricsImageFsAvailable} {
				data, err := store.GetNodeMetric(name)
				if full {
					require.NoError(t, err)
					require.Equal(t, float64(42), data.Value)
				} else {
					require.Error(t, err)
				}
			}
			data, err := store.GetPodVolumeMetric("pod", "volume", consts.MetricsPodVolumeAvailable)
			if full {
				require.NoError(t, err)
				require.Equal(t, float64(42), data.Value)
			} else {
				require.Error(t, err)
			}
			for _, name := range []string{consts.MetricsContainerRootfsUsed, consts.MetricsLogsAvailable} {
				data, err := store.GetContainerMetric("pod", "container", name)
				if full {
					require.NoError(t, err)
					require.Equal(t, float64(42), data.Value)
				} else {
					require.Error(t, err)
				}
			}
		})
	}
}
