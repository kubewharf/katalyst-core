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

package metric

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	metaconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
	kubeletmetric "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/kubelet"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func TestKubeletMemoryRawCollectionWiring(t *testing.T) {
	t.Parallel()
	var summaryCalls, configCalls int32
	available, working, nodeAvailable := uint64(4), uint64(96), uint64(14)
	summary := &statsapi.Summary{Node: statsapi.NodeStats{NodeName: "test-node", StartTime: metav1.NewTime(time.Now().Add(-time.Hour)), Memory: &statsapi.MemoryStats{AvailableBytes: &nodeAvailable, WorkingSetBytes: &working}, SystemContainers: []statsapi.ContainerStats{{Name: "pods", Memory: &statsapi.MemoryStats{Time: metav1.Now(), AvailableBytes: &available, WorkingSetBytes: &working}}}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stats/summary" {
			atomic.AddInt32(&configCalls, 1)
			http.Error(w, "configz unavailable", http.StatusForbidden)
			return
		}
		atomic.AddInt32(&summaryCalls, 1)
		json.NewEncoder(w).Encode(summary)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{NodeName: "test-node", KubeletConfiguration: &global.KubeletConfiguration{KubeletReadOnlyPort: server.Listener.Addr().(*net.TCPAddr).Port, KubeletSummaryEndpoint: "stats/summary", KubeletConfigEndpoint: "configz"}}
	conf := &metaconfig.MetricConfiguration{MetricProvisions: []string{metaconfig.MetricProvisionerKubelet}, DefaultInterval: time.Hour, ProvisionerIntervals: map[string]time.Duration{metaconfig.MetricProvisionerKubelet: 15 * time.Second}, KubeletMetricConfiguration: &metaconfig.KubeletMetricConfiguration{}}
	fetcher := NewMetricsFetcher(base, conf, metrics.DummyMetrics{}, &pod.PodFetcherStub{}, nil).(*MetricsFetcherImpl)
	require.Len(t, fetcher.provisioners, 1)
	require.Equal(t, 15*time.Second, fetcher.intervals[metaconfig.MetricProvisionerKubelet])
	fetcher.init(context.Background())
	s := fetcher.GetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey).(*kubeletmetric.MemoryPressureSnapshot)
	require.Equal(t, int64(4), s.AvailableBytes)
	require.Equal(t, int64(100), s.CapacityBytes)
	require.Equal(t, int64(110), s.NodeCapacityBytes)
	require.Equal(t, int32(1), atomic.LoadInt32(&summaryCalls))
	require.Zero(t, atomic.LoadInt32(&configCalls))
}
