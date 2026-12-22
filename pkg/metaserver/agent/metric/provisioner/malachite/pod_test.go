/*
Copyright 2022 The Katalyst Authors.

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

package malachite

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/malachite/client"
	mt "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/malachite/types"
	metrictypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

type metricTargetFetcher struct {
	pod.PodFetcherStub
	target   metrictypes.PodMetricTarget
	targets  []metrictypes.PodMetricTarget
	listErr  error
	empty    bool
	revision uint64
}

func (f *metricTargetFetcher) GetPodMetricTargets(context.Context) ([]metrictypes.PodMetricTarget, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.empty {
		return nil, nil
	}
	if f.targets != nil {
		return f.targets, nil
	}
	return []metrictypes.PodMetricTarget{f.target}, nil
}

func (f *metricTargetFetcher) ResolvePodMetricTarget(context.Context, *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	target := f.target
	if f.revision != 0 {
		target.MappingRevision = f.revision
	}
	return target, true, f.listErr
}

type removedMetricTargetFetcher struct {
	metricTargetFetcher
	resolves int
	goneOn   int
}

func (f *removedMetricTargetFetcher) ResolvePodMetricTarget(ctx context.Context, p *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	f.resolves++
	if f.resolves == f.goneOn {
		return metrictypes.PodMetricTarget{}, true, metrictypes.ErrPodMetricTargetGone
	}
	return f.metricTargetFetcher.ResolvePodMetricTarget(ctx, p)
}

func TestPodMetricsRequireLiveMappingValidation(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		changed := changed
		t.Run(map[bool]string{false: "unchanged", true: "changed"}[changed], func(t *testing.T) {
			t.Parallel()
			target := metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target", Name: "target", Namespace: "default"}}, CgroupPath: "/target", MappingRevision: 1}
			f := &metricTargetFetcher{target: target}
			var reads int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&reads, 1)
				subsys := mt.SubSystemGroupsV1{}
				subsys.Cpuacct.V1.CPUData = &mt.CPUCgDataV1{CPUUsageRatio: 2, UpdateTime: time.Now().Unix()}
				raw, err := json.Marshal(subsys)
				require.NoError(t, err)
				require.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: raw}}))
			}))
			defer server.Close()
			c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
			c.SetURL(map[string]string{client.CgroupResource: server.URL})
			dir := t.TempDir()
			m := &MalachiteMetricsProvisioner{podFetcher: f, metricStore: utilmetric.NewMetricStore(), malachiteClient: c, cgroupStatFn: func(string) (os.FileInfo, error) {
				if changed {
					f.revision = 2
				}
				return os.Stat(dir)
			}}
			require.NoError(t, m.updatePodMetrics(context.Background()))
			data, err := m.metricStore.GetPodMetric("target", "/target", 1, consts.MetricCPUUsageCgroup, -1)
			if changed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, float64(2), data.Value)
			}
			require.Equal(t, int32(1), atomic.LoadInt32(&reads), "mapping validation does not duplicate the raw stats request")
		})
	}
}

func TestRemovedPodMetricTargetInvalidatesSample(t *testing.T) {
	t.Parallel()
	for _, goneOn := range []int{1, 2} {
		goneOn := goneOn
		t.Run([]string{"before read", "after read"}[goneOn-1], func(t *testing.T) {
			t.Parallel()
			f := &removedMetricTargetFetcher{goneOn: goneOn, metricTargetFetcher: metricTargetFetcher{
				target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1},
			}}
			var reads int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&reads, 1)
				assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: json.RawMessage(`{}`)}}))
			}))
			defer server.Close()
			c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
			c.SetURL(map[string]string{client.CgroupResource: server.URL})
			store := utilmetric.NewMetricStore()
			store.SetPodMetrics("target", utilmetric.PodMetricData{
				CgroupPath: "/target", MappingRevision: 1,
				Metrics: map[string]utilmetric.MetricData{consts.MetricMemRssCgroup: {Value: 99}},
			})
			m := &MalachiteMetricsProvisioner{malachiteClient: c, metricStore: store}
			processor := func(metrictypes.PodMetricTarget) func(*mt.MalachiteCgroupInfo, *podMetricWriter) error {
				return func(_ *mt.MalachiteCgroupInfo, sample *podMetricWriter) error {
					sample.SetCgroupMetric("/target", consts.MetricMemRssCgroup, utilmetric.MetricData{Value: 7})
					return nil
				}
			}
			data, err := m.collectPodMetrics(context.Background(), f, f.target, processor)
			require.ErrorIs(t, err, metrictypes.ErrPodMetricTargetGone)
			require.Empty(t, data.Metrics)
			require.Equal(t, int32(goneOn-1), atomic.LoadInt32(&reads))
			store.SetPodMetrics("target", data)
			_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
			require.Error(t, err)
		})
	}
}

type failedReadMetricTargetFetcher struct {
	metricTargetFetcher
	resolves    int
	postHandled bool
	postErr     error
}

func (f *failedReadMetricTargetFetcher) ResolvePodMetricTarget(ctx context.Context, p *v1.Pod) (metrictypes.PodMetricTarget, bool, error) {
	f.resolves++
	if f.resolves > 1 {
		return metrictypes.PodMetricTarget{}, f.postHandled, f.postErr
	}
	return f.metricTargetFetcher.ResolvePodMetricTarget(ctx, p)
}

func TestFailedPodMetricReadRechecksTerminalRemoval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		postHandled bool
		postErr     error
		cancel      bool
		status      int
		wantGone    bool
	}{
		{name: "terminal deletion on HTTP failure", postHandled: true, postErr: metrictypes.ErrPodMetricTargetGone, status: http.StatusServiceUnavailable, wantGone: true},
		{name: "terminal deletion on stats failure", postHandled: true, postErr: metrictypes.ErrPodMetricTargetGone, status: http.StatusOK, wantGone: true},
		{name: "mapping still valid", postHandled: true, status: http.StatusServiceUnavailable},
		{name: "permission failure", postHandled: true, postErr: os.ErrPermission, status: http.StatusServiceUnavailable},
		{name: "mapping unavailable", postHandled: true, postErr: errors.New("mapping unavailable"), status: http.StatusServiceUnavailable},
		{name: "source not handled", postErr: metrictypes.ErrPodMetricTargetGone, status: http.StatusServiceUnavailable},
		{name: "caller canceled", postHandled: true, postErr: metrictypes.ErrPodMetricTargetGone, status: http.StatusServiceUnavailable, cancel: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target := metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}
			f := &failedReadMetricTargetFetcher{
				metricTargetFetcher: metricTargetFetcher{target: target},
				postHandled:         tc.postHandled, postErr: tc.postErr,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var reads int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&reads, 1)
				if tc.cancel {
					cancel()
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Status: 1}))
				}
			}))
			defer server.Close()
			c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
			c.SetURL(map[string]string{client.CgroupResource: server.URL})
			store := utilmetric.NewMetricStore()
			store.SetPodMetrics("target", utilmetric.PodMetricData{
				CgroupPath: "/target", MappingRevision: 1,
				Metrics: map[string]utilmetric.MetricData{consts.MetricMemRssCgroup: {Value: 99}},
			})
			m := &MalachiteMetricsProvisioner{malachiteClient: c, metricStore: store}
			data, err := m.collectPodMetrics(ctx, f, target)
			require.Error(t, err)
			assert.Equal(t, tc.wantGone, errors.Is(err, metrictypes.ErrPodMetricTargetGone))
			if tc.cancel {
				assert.Equal(t, 1, f.resolves)
			} else {
				assert.Equal(t, 2, f.resolves)
				if !tc.wantGone {
					assert.Contains(t, err.Error(), "invalid http response status code 503")
				}
			}
			assert.Equal(t, int32(1), atomic.LoadInt32(&reads)) // Recheck mapping, never retry the raw request.
			require.Empty(t, data.Metrics)
			store.SetPodMetrics("target", data)
			_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
			require.Error(t, err)
		})
	}
}

func TestCgroupSamplingKeepsLegacyFieldAndTimestampSemantics(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"V1", "V2"} {
		version := version
		for _, stamp := range []int64{0, time.Now().Add(-time.Minute).Unix(), time.Now().Add(time.Minute).Unix()} {
			stamp := stamp
			t.Run(version+"/"+time.Unix(stamp, 0).Format(time.RFC3339), func(t *testing.T) {
				t.Parallel()
				mem := map[string]interface{}{"update_time": stamp, "total_rss": nil, "numa_stat": []interface{}{map[string]interface{}{"numa_name": "N0", "hierarchical_total": 1}}}
				if version == "V2" {
					mem = map[string]interface{}{"update_time": stamp, "mem_stats": map[string]interface{}{"anon": nil}, "mem_numa_stats": map[string]interface{}{"N0": map[string]interface{}{"anon": 1}}}
				}
				raw, err := json.Marshal(map[string]interface{}{"Memory": map[string]interface{}{"Memory": map[string]interface{}{version: mem}}})
				require.NoError(t, err)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: version, SubSystemGroups: raw}}))
				}))
				defer server.Close()
				c := client.NewMalachiteClient(nil, metrics.DummyMetrics{})
				c.SetURL(map[string]string{client.CgroupResource: server.URL})
				stats, err := c.GetCgroupStats("/target")
				require.NoError(t, err)
				m := &MalachiteMetricsProvisioner{metricStore: utilmetric.NewMetricStore(), baseConf: global.NewBaseConfiguration(), malachiteClient: c}
				m.processContainerMemoryData("uid", "container", stats)
				m.processCgroupMemoryData("/target", stats)
				container, err := m.metricStore.GetContainerMetric("uid", "container", consts.MetricMemRssContainer)
				require.NoError(t, err)
				require.Zero(t, container.Value)
				require.Equal(t, stamp, container.Time.Unix())
				cgroup, err := m.metricStore.GetCgroupMetric("/target", consts.MetricMemRssCgroup)
				require.NoError(t, err)
				require.Equal(t, container, cgroup)
				dir := t.TempDir()
				m.cgroupStatFn = func(string) (os.FileInfo, error) { return os.Stat(dir) }
				f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "whole"}}, CgroupPath: "/target", MappingRevision: 1}}
				whole, err := m.collectPodMetrics(context.Background(), f, f.target, m.preparePodMemoryMetrics)
				require.NoError(t, err)
				require.Equal(t, container, whole.Metrics[consts.MetricMemRssCgroup])
			})
		}
	}
}

func TestPodMetricMemoryFailureDoesNotAbortSharedRead(t *testing.T) {
	t.Parallel()
	f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}}
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: json.RawMessage(`{}`)}}))
	}))
	defer server.Close()
	c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
	c.SetURL(map[string]string{client.CgroupResource: server.URL})
	m := &MalachiteMetricsProvisioner{podFetcher: f, metricStore: utilmetric.NewMetricStore(), malachiteClient: c, cgroupStatFn: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }}
	data, collectErr := m.collectPodMetrics(context.Background(), f, f.target, m.preparePodMemoryMetrics)
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls))
	assert.ErrorIs(t, collectErr, os.ErrNotExist)
	assert.Empty(t, data.Metrics)
	m.metricStore.SetPodMetrics("target", data)
	_, err := m.metricStore.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.Error(t, err)
	assert.False(t, errors.Is(err, os.ErrNotExist)) // the cache reports missing data, not the collection cause
}

func TestPodMetricResourcesShareReadAndIsolateMemoryFailures(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing directory", "changed directory", "invalid NUMA", "request failure", "changed mapping"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}}
			subsys := mt.SubSystemGroupsV1{}
			subsys.Memory.V1.MemoryV1Data = &mt.MemoryCgDataV1{TotalRss: 7, UpdateTime: time.Now().Unix(), NumaStats: []mt.NumaStatsV1{{NumaName: "N-1"}}}
			subsys.Cpuacct.V1.CPUData = &mt.CPUCgDataV1{CPUUsageRatio: 2, UpdateTime: time.Now().Unix()}
			subsys.Blkio.V1.BlkIOData = &mt.BlkIOCgDataV1{BpfFsData: mt.BpfFsData{FsRead: 3}}
			raw, err := json.Marshal(subsys)
			require.NoError(t, err)
			var reads, prepared, processed int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&reads, 1)
				assert.Equal(t, int32(2), atomic.LoadInt32(&prepared))
				if mode == "request failure" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: raw}}))
			}))
			defer server.Close()
			c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
			c.SetURL(map[string]string{client.CgroupResource: server.URL})
			directory, other := t.TempDir(), t.TempDir()
			statsCalls := 0
			m := &MalachiteMetricsProvisioner{malachiteClient: c, cgroupStatFn: func(string) (os.FileInfo, error) {
				statsCalls++
				if mode == "missing directory" {
					return nil, os.ErrNotExist
				}
				if mode == "changed directory" && statsCalls%2 == 0 {
					return os.Stat(other)
				}
				return os.Stat(directory)
			}}
			// Test-only resource processors consume the real decoded CPU/IO fields.
			// This exercises test-only extensions; production IO remains unsupported.
			cpu := func(target metrictypes.PodMetricTarget) func(*mt.MalachiteCgroupInfo, *podMetricWriter) error {
				atomic.AddInt32(&prepared, 1)
				return func(stats *mt.MalachiteCgroupInfo, sample *podMetricWriter) error {
					atomic.AddInt32(&processed, 1)
					sample.SetCgroupMetric(target.CgroupPath, consts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: stats.V1.Cpu.CPUUsageRatio})
					return nil
				}
			}
			io := func(target metrictypes.PodMetricTarget) func(*mt.MalachiteCgroupInfo, *podMetricWriter) error {
				atomic.AddInt32(&prepared, 1)
				return func(stats *mt.MalachiteCgroupInfo, sample *podMetricWriter) error {
					atomic.AddInt32(&processed, 1)
					sample.SetCgroupMetric(target.CgroupPath, consts.MetricBlkioReadIopsCgroup, utilmetric.MetricData{Value: float64(stats.V1.Blkio.BpfFsData.FsRead)})
					if mode == "changed mapping" {
						f.revision = 2
					}
					return nil
				}
			}
			store := utilmetric.NewMetricStore()
			for round := 0; round < 2; round++ {
				f.revision = 0
				atomic.StoreInt32(&prepared, 0)
				atomic.StoreInt32(&processed, 0)
				store.SetPodMetrics("target", utilmetric.PodMetricData{
					CgroupPath: "/target", MappingRevision: 1,
					Metrics: map[string]utilmetric.MetricData{
						consts.MetricMemRssCgroup: {Value: 99}, consts.MetricCPUUsageCgroup: {Value: 99}, consts.MetricBlkioReadIopsCgroup: {Value: 99},
					},
					NumaMetrics: map[int]map[string]utilmetric.MetricData{0: {consts.MetricsMemTotalPerNumaCgroup: {Value: 99}}},
				})
				data, collectErr := m.collectPodMetrics(context.Background(), f, f.target, m.preparePodMemoryMetrics, cpu, io)
				assert.Equal(t, int32(round+1), atomic.LoadInt32(&reads))
				store.SetPodMetrics("target", data)
				if mode == "request failure" || mode == "changed mapping" {
					require.Error(t, collectErr)
					assert.Empty(t, data.Metrics)
					assert.Empty(t, data.NumaMetrics)
					if mode == "request failure" {
						assert.Zero(t, atomic.LoadInt32(&processed))
					}
					for _, name := range []string{consts.MetricCPUUsageCgroup, consts.MetricBlkioReadIopsCgroup, consts.MetricMemRssCgroup} {
						_, err = store.GetPodMetric("target", "/target", 1, name, -1)
						require.Error(t, err)
					}
					_, err = store.GetPodMetric("target", "/target", 1, consts.MetricsMemTotalPerNumaCgroup, 0)
					require.Error(t, err)
					continue
				}
				require.Error(t, collectErr) // resource failure does not discard valid data
				assert.Equal(t, int32(2), atomic.LoadInt32(&processed))
				for name, expected := range map[string]float64{consts.MetricCPUUsageCgroup: 2, consts.MetricBlkioReadIopsCgroup: 3} {
					value, err := store.GetPodMetric("target", "/target", 1, name, -1)
					require.NoError(t, err)
					assert.Equal(t, expected, value.Value)
				}
				_, err = store.GetPodMetric("target", "/target", 1, consts.MetricsMemTotalPerNumaCgroup, 0)
				require.Error(t, err)
				_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
				if mode == "invalid NUMA" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
		})
	}
}

func TestPodMetricCollectionSingleReadAndFailure(t *testing.T) {
	t.Parallel()
	f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target", Name: "workload", Namespace: "default"}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "one"}, {Name: "two"}}}}, CgroupPath: "/target", MappingRevision: 1}}
	var calls int32
	var fail int32
	var invalidNuma int32
	subsys := mt.SubSystemGroupsV1{}
	subsys.Memory.V1.MemoryV1Data = &mt.MemoryCgDataV1{TotalRss: 7, TotalCache: 9, MemoryUsageInBytes: 20, UpdateTime: time.Now().Unix(), NumaStats: []mt.NumaStatsV1{{NumaName: "N0", HierarchicalTotal: 3, HierarchicalFile: 1, HierarchicalAnon: 2}}}
	raw, err := json.Marshal(subsys)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if atomic.LoadInt32(&fail) != 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		reply := raw
		if atomic.LoadInt32(&invalidNuma) != 0 {
			invalid := subsys
			invalid.Memory.V1.MemoryV1Data.NumaStats = []mt.NumaStatsV1{{NumaName: "N-1"}}
			encoded, marshalErr := json.Marshal(invalid)
			assert.NoError(t, marshalErr)
			reply = encoded
		}
		assert.Equal(t, "/target", r.URL.Query().Get(client.CgroupPathParamKey))
		assert.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: reply}}))
	}))
	defer server.Close()
	store := utilmetric.NewMetricStore()
	c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
	c.SetURL(map[string]string{client.CgroupResource: server.URL})
	directory := t.TempDir()
	m := &MalachiteMetricsProvisioner{podFetcher: f, metricStore: store, malachiteClient: c, cgroupStatFn: func(string) (os.FileInfo, error) { return os.Stat(directory) }}
	f.PodList = []*v1.Pod{f.target.Pod}
	containers, err := c.GetAllPodContainersStats(context.Background())
	require.NoError(t, err)
	assert.Empty(t, containers.Stats)
	assert.Empty(t, containers.PodUIDSet)
	assert.Zero(t, atomic.LoadInt32(&calls))
	for round := 0; round < 2; round++ {
		require.NoError(t, m.updatePodMetrics(context.Background()))
		data, err := store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
		require.NoError(t, err)
		assert.Equal(t, float64(7), data.Value)
		numa, err := store.GetPodMetric("target", "/target", 1, consts.MetricsMemTotalPerNumaCgroup, 0)
		require.NoError(t, err)
		assert.Equal(t, float64(3<<pageShift), numa.Value)
		assert.Equal(t, int32(round+1), atomic.LoadInt32(&calls))
	}
	atomic.StoreInt32(&fail, 1)
	require.NoError(t, m.updatePodMetrics(context.Background()))
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.Error(t, err)
	assert.Equal(t, int32(3), atomic.LoadInt32(&calls))
	atomic.StoreInt32(&fail, 0)
	require.NoError(t, m.updatePodMetrics(context.Background()))
	atomic.StoreInt32(&invalidNuma, 1)
	require.NoError(t, m.updatePodMetrics(context.Background()))
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.NoError(t, err)
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricsMemTotalPerNumaCgroup, 0)
	require.Error(t, err) // the failed NUMA result replaces the previous valid NUMA sample
	atomic.StoreInt32(&invalidNuma, 0)
	require.NoError(t, m.updatePodMetrics(context.Background()))
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricsMemTotalPerNumaCgroup, 0)
	require.NoError(t, err)
	changedFile := false
	other := t.TempDir()
	m.cgroupStatFn = func(string) (os.FileInfo, error) {
		if changedFile {
			return os.Stat(other)
		}
		changedFile = true
		return os.Stat(directory)
	}
	require.NoError(t, m.updatePodMetrics(context.Background()))
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.Error(t, err)
	m.cgroupStatFn = func(string) (os.FileInfo, error) { return os.Stat(directory) }
	require.NoError(t, m.updatePodMetrics(context.Background()))
	f.listErr = errors.New("inventory failed")
	require.ErrorIs(t, m.updatePodMetrics(context.Background()), f.listErr)
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.NoError(t, err) // retained, but the source-bound business reader rejects this inventory
	f.listErr = nil
	f.empty = true
	require.NoError(t, m.updatePodMetrics(context.Background()))
	_, err = store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
	require.Error(t, err)
}

func TestUpdatePodMetricsInvalidInventoryPreservesSamples(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"unsupported provider", "inventory failure", "nil target", "empty UID", "duplicate UID", "empty inventory"} {
		scenario := scenario
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			store := utilmetric.NewMetricStore()
			target := metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}
			store.SetPodMetrics("target", utilmetric.PodMetricData{
				CgroupPath: "/target", MappingRevision: 1,
				Metrics: map[string]utilmetric.MetricData{consts.MetricMemRssCgroup: {Value: 99}},
			})
			f := &metricTargetFetcher{target: target}
			m := &MalachiteMetricsProvisioner{podFetcher: f, metricStore: store}
			switch scenario {
			case "unsupported provider":
				m.podFetcher = &pod.PodFetcherStub{}
			case "inventory failure":
				f.listErr = errors.New("inventory failed")
			case "nil target":
				f.targets = []metrictypes.PodMetricTarget{target, {}}
			case "empty UID":
				f.targets = []metrictypes.PodMetricTarget{target, {Pod: &v1.Pod{}}}
			case "duplicate UID":
				f.targets = []metrictypes.PodMetricTarget{target, target}
			case "empty inventory":
				f.empty = true
			}
			// No client is installed: invalid inventories must return before any collection.
			updateErr := m.updatePodMetrics(context.Background())
			switch scenario {
			case "unsupported provider", "empty inventory":
				require.NoError(t, updateErr)
			case "inventory failure":
				require.ErrorIs(t, updateErr, f.listErr)
			default:
				require.Error(t, updateErr)
			}
			data, err := store.GetPodMetric("target", "/target", 1, consts.MetricMemRssCgroup, -1)
			if scenario == "empty inventory" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, float64(99), data.Value)
			}
		})
	}
}

func TestUpdatePodMetricsContinuesAfterTargetFailure(t *testing.T) {
	t.Parallel()
	good := metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "good"}}, CgroupPath: "/good", MappingRevision: 1}
	bad := metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "bad"}}, CgroupPath: "/bad", MappingRevision: 1}
	f := &metricTargetFetcher{target: good, targets: []metrictypes.PodMetricTarget{bad, good}}
	var reads int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&reads, 1)
		assert.Equal(t, "/good", r.URL.Query().Get(client.CgroupPathParamKey))
		subsys := mt.SubSystemGroupsV1{}
		subsys.Memory.V1.MemoryV1Data = &mt.MemoryCgDataV1{TotalRss: 7, UpdateTime: time.Now().Unix()}
		subsys.Cpuacct.V1.CPUData = &mt.CPUCgDataV1{CPUUsageRatio: 2, UpdateTime: time.Now().Unix()}
		raw, err := json.Marshal(subsys)
		require.NoError(t, err)
		require.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: "V1", SubSystemGroups: raw}}))
	}))
	defer server.Close()
	c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
	c.SetURL(map[string]string{client.CgroupResource: server.URL})
	store := utilmetric.NewMetricStore()
	for _, uid := range []string{"bad", "deleted"} {
		store.SetPodMetrics(uid, utilmetric.PodMetricData{
			CgroupPath: "/" + uid, MappingRevision: 1,
			Metrics: map[string]utilmetric.MetricData{consts.MetricMemRssCgroup: {Value: 99}},
		})
	}
	directory := t.TempDir()
	m := &MalachiteMetricsProvisioner{
		podFetcher: f, malachiteClient: c, metricStore: store,
		cgroupStatFn: func(string) (os.FileInfo, error) { return os.Stat(directory) },
	}
	require.NoError(t, m.updatePodMetrics(context.Background()))
	assert.Equal(t, int32(1), atomic.LoadInt32(&reads))
	for name, expected := range map[string]float64{consts.MetricMemRssCgroup: 7, consts.MetricCPUUsageCgroup: 2} {
		data, err := store.GetPodMetric("good", "/good", 1, name, -1)
		require.NoError(t, err)
		assert.Equal(t, expected, data.Value)
	}
	for _, uid := range []string{"bad", "deleted"} {
		_, err := store.GetPodMetric(uid, "/"+uid, 1, consts.MetricMemRssCgroup, -1)
		require.Error(t, err)
	}
}

func TestPrepareCgroupIdentityCheck(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"same directory", "prepare failure", "recheck failure", "rebuilt directory", "default stat"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			directory, other := t.TempDir(), t.TempDir()
			calls := 0
			m := &MalachiteMetricsProvisioner{cgroupStatFn: func(path string) (os.FileInfo, error) {
				assert.Equal(t, directory, path)
				calls++
				if mode == "prepare failure" || (mode == "recheck failure" && calls == 2) {
					return nil, os.ErrNotExist
				}
				if mode == "rebuilt directory" && calls == 2 {
					return os.Stat(other)
				}
				return os.Stat(path)
			}}
			if mode == "default stat" {
				m.cgroupStatFn = nil
			}
			check := m.prepareCgroupIdentityCheck(directory)
			if mode != "default stat" {
				assert.Equal(t, 1, calls) // capture must precede the shared read
			}
			err := check()
			switch mode {
			case "prepare failure", "recheck failure":
				assert.ErrorIs(t, err, os.ErrNotExist)
			case "rebuilt directory":
				require.Error(t, err)
			default:
				require.NoError(t, err)
			}
			if mode == "prepare failure" {
				assert.Equal(t, 1, calls) // a failed capture is not retried after the read
			} else if mode != "default stat" {
				assert.Equal(t, 2, calls)
			}
		})
	}
}

func TestPodMetricCollectionRejectsMissingResources(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"V1", "V2"} {
		version := version
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}}
			updated := time.Now().Unix()
			var reply json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewEncoder(w).Encode(mt.MalachiteCgroupResponse{Data: mt.CgroupDataInner{CgroupType: version, SubSystemGroups: reply}}))
			}))
			defer server.Close()
			c := client.NewMalachiteClient(f, metrics.DummyMetrics{})
			c.SetURL(map[string]string{client.CgroupResource: server.URL})
			dir := t.TempDir()
			store := utilmetric.NewMetricStore()
			m := &MalachiteMetricsProvisioner{podFetcher: f, metricStore: store, malachiteClient: c, cgroupStatFn: func(string) (os.FileInfo, error) { return os.Stat(dir) }}
			for _, mode := range []string{"missing", "null", "empty wrappers", "missing memory", "missing cpu", "zero timestamp", "valid zero"} {
				cpu := map[string]interface{}{"update_time": updated, "cpu_usage_ratio": 0}
				memory := map[string]interface{}{"update_time": updated, "total_rss": 0, "mem_stats": map[string]interface{}{"anon": 0}, "numa_stat": []interface{}{map[string]interface{}{"numa_name": "N0"}}, "mem_numa_stats": map[string]interface{}{"N0": map[string]interface{}{}}}
				if mode == "zero timestamp" {
					cpu["update_time"], memory["update_time"] = 0, 0
				}
				resources := map[string]interface{}{}
				switch mode {
				case "null":
					resources["Memory"], resources["Cpuacct"] = nil, nil
				case "empty wrappers":
					resources["Memory"], resources["Cpuacct"] = map[string]interface{}{}, map[string]interface{}{}
				case "missing memory":
					resources["Cpuacct"] = map[string]interface{}{"Cpu": map[string]interface{}{version: cpu}}
				case "missing cpu":
					resources["Memory"] = map[string]interface{}{"Memory": map[string]interface{}{version: memory}}
				case "zero timestamp", "valid zero":
					resources["Cpuacct"] = map[string]interface{}{"Cpu": map[string]interface{}{version: cpu}}
					resources["Memory"] = map[string]interface{}{"Memory": map[string]interface{}{version: memory}}
				}
				var err error
				reply, err = json.Marshal(resources)
				require.NoError(t, err)
				store.SetPodMetrics("target", utilmetric.PodMetricData{CgroupPath: "/target", MappingRevision: 1, Metrics: map[string]utilmetric.MetricData{consts.MetricCPUUsageCgroup: {Value: 99}, consts.MetricMemRssCgroup: {Value: 99}}})
				require.NoError(t, m.updatePodMetrics(context.Background()))
				for name, available := range map[string]bool{
					consts.MetricCPUUsageCgroup: mode == "missing memory" || mode == "valid zero" || mode == "zero timestamp",
					consts.MetricMemRssCgroup:   mode == "missing cpu" || mode == "valid zero" || mode == "zero timestamp",
				} {
					data, err := store.GetPodMetric("target", "/target", 1, name, -1)
					if !available {
						require.Error(t, err, "%s: %s", mode, name)
						continue
					}
					require.NoError(t, err, "%s: %s", mode, name)
					require.Zero(t, data.Value)
					if mode == "zero timestamp" {
						require.Zero(t, data.Time.Unix())
					} else {
						require.Equal(t, updated, data.Time.Unix())
					}
				}
			}
		})
	}
}

func TestPodMetricCollectionRejectsChangedMapping(t *testing.T) {
	t.Parallel()
	f := &metricTargetFetcher{target: metrictypes.PodMetricTarget{Pod: &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "target"}}, CgroupPath: "/target", MappingRevision: 1}, revision: 2}
	m := &MalachiteMetricsProvisioner{}
	data, err := m.collectPodMetrics(context.Background(), f, f.target)
	require.Error(t, err) // rejected before any HTTP call
	assert.Empty(t, data.Metrics)
}
