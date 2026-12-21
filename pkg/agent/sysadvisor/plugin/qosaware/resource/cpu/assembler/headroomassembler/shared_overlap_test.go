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
package headroomassembler

import (
	"testing"
	"time"

	info "github.com/google/cadvisor/info/v1"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	nodeapi "github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	"github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/cpu/region"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	pkgconsts "github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	metaservercnr "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/cnr"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

// Headroom is a scheduling capacity estimate, not a physical CPU allocation.
func TestSharedOverlapHeadroom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                             string
		binding, util, overlap, hard     bool
		regionType                       configapi.QoSRegionType
		packageName                      string
		mixedDedicated                   bool
		quota                            float64
		zeroSupply                       bool
		maxOversoldRate, maxCapacityRate float64
		wantNUMAMilli                    map[int]int64
	}{
		{name: "binding_util", binding: true, util: true, overlap: true, wantNUMAMilli: map[int]int64{0: 6750, 1: 6750}},
		{name: "binding_default", binding: true, overlap: true, wantNUMAMilli: map[int]int64{0: 3000, 1: 3000}},
		{name: "global_util", util: true, overlap: true, wantNUMAMilli: map[int]int64{0: 7000, 1: 6000}},
		{name: "global_default", overlap: true, wantNUMAMilli: map[int]int64{0: 3000, 1: 2000}},
		{name: "binding_nonoverlap", binding: true, util: true, wantNUMAMilli: map[int]int64{0: 12000, 1: 12000}},
		{name: "global_nonoverlap", util: true, wantNUMAMilli: map[int]int64{0: 12000, 1: 12000}},
		{name: "hard_partition", binding: true, util: true, overlap: true, hard: true, wantNUMAMilli: map[int]int64{0: 6750, 1: 6750}},
		{name: "dedicated_region", binding: true, util: true, overlap: true, regionType: configapi.QoSRegionTypeDedicated, wantNUMAMilli: map[int]int64{0: 6750, 1: 6750}},
		{name: "isolation_region", binding: true, util: true, overlap: true, regionType: configapi.QoSRegionTypeIsolation, wantNUMAMilli: map[int]int64{0: 6750, 1: 6750}},
		{name: "resource_package", binding: true, util: true, overlap: true, packageName: "package-a", wantNUMAMilli: map[int]int64{0: 6750, 1: 6750}},
		{name: "mixed_binding", binding: true, util: true, overlap: true, mixedDedicated: true, wantNUMAMilli: map[int]int64{0: 6750, 1: 12000}},
		{name: "mixed_binding_global", util: true, overlap: true, mixedDedicated: true, wantNUMAMilli: map[int]int64{0: 7000, 1: 12000}},
		{name: "binding_oversold_rate", binding: true, util: true, overlap: true, maxOversoldRate: 1, wantNUMAMilli: map[int]int64{0: 2250, 1: 2250}},
		{name: "binding_capacity_rate", binding: true, util: true, overlap: true, maxCapacityRate: .125, wantNUMAMilli: map[int]int64{0: 6000, 1: 6000}},
		{name: "binding_quota", binding: true, util: true, overlap: true, quota: 1, wantNUMAMilli: map[int]int64{0: 3000, 1: 3000}},
		{name: "global_quota", util: true, overlap: true, quota: 1, wantNUMAMilli: map[int]int64{0: 2000, 1: 1000}},
		{name: "global_oversold_rate", util: true, overlap: true, maxOversoldRate: 1, wantNUMAMilli: map[int]int64{0: 2000, 1: 2000}},
		{name: "global_capacity_rate", util: true, overlap: true, maxCapacityRate: .125, wantNUMAMilli: map[int]int64{0: 6000, 1: 6000}},
		{name: "global_zero_supply", util: true, overlap: true, zeroSupply: true, wantNUMAMilli: map[int]int64{0: 0, 1: 0}},
		{name: "zero_supply", binding: true, util: true, overlap: true, zeroSupply: true, wantNUMAMilli: map[int]int64{0: 0, 1: 0}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conf := generateTestConfiguration(t, t.TempDir(), t.TempDir())
			d := conf.GetDynamicConfiguration()
			d.EnableReclaim = true
			d.AllowSharedCoresOverlapReclaimedCores = tc.overlap
			d.EnableRampUpReclaimHardPartition = tc.hard
			d.CPUUtilBasedConfiguration.Enable = tc.util
			d.CPUUtilBasedConfiguration.MaxOversoldRate = 3
			d.TargetReclaimedCoreUtilization = .6
			d.MaxReclaimedCoreUtilization = .9
			d.MaxHeadroomCapacityRate = 1
			if tc.maxOversoldRate > 0 {
				d.CPUUtilBasedConfiguration.MaxOversoldRate = tc.maxOversoldRate
			}
			if tc.maxCapacityRate > 0 {
				d.MaxHeadroomCapacityRate = tc.maxCapacityRate
			}
			d.DisableDedicatedCoresOverlapReclaimedCores = tc.mixedDedicated
			mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
			cache, err := metacache.NewMetaCacheImp(conf, metricspool.DummyMetricsEmitterPool{}, mf)
			require.NoError(t, err)
			masks := types.TopologyAwareAssignment{0: machine.MustParse("0-1,48-49"), 1: machine.MustParse("24-25,72-73")}
			require.NoError(t, cache.SetPoolInfo(commonstate.PoolNameReclaim, &types.PoolInfo{PoolName: commonstate.PoolNameReclaim, TopologyAwareAssignments: masks}))
			cnr := &nodeapi.CustomNodeResource{}
			cnr.Status.TopologyZone = []*nodeapi.TopologyZone{{Type: nodeapi.TopologyTypeSocket, Name: "0", Children: []*nodeapi.TopologyZone{{Type: nodeapi.TopologyTypeNuma, Name: "0", Resources: nodeapi.Resources{Allocatable: &v1.ResourceList{consts.ReclaimedResourceMilliCPU: resource.MustParse("10000")}}}, {Type: nodeapi.TopologyTypeNuma, Name: "1", Resources: nodeapi.Resources{Allocatable: &v1.ResourceList{consts.ReclaimedResourceMilliCPU: resource.MustParse("10000")}}}}}}
			var pods []*v1.Pod
			if tc.binding {
				for _, n := range []string{"0", "1"} {
					pods = append(pods, &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: k8stypes.UID(n), Annotations: map[string]string{consts.PodAnnotationQoSLevelKey: consts.PodAnnotationQoSLevelReclaimedCores, consts.PodAnnotationNUMABindResultKey: n}}, Status: v1.PodStatus{Phase: v1.PodRunning}})
				}
			}
			if tc.mixedDedicated {
				pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "dedicated-pod", Annotations: map[string]string{consts.PodAnnotationQoSLevelKey: consts.PodAnnotationQoSLevelDedicatedCores}}, Status: v1.PodStatus{Phase: v1.PodRunning}}
				pods = append(pods, pod)
				require.NoError(t, cache.SetContainerInfo(string(pod.UID), "container", &types.ContainerInfo{QoSLevel: consts.PodAnnotationQoSLevelDedicatedCores, OwnerPoolName: "dedicated", TopologyAwareAssignments: types.TopologyAwareAssignment{1: masks[1]}}))
			}
			ms := generateTestMetaServer(t, cnr, pods, mf)
			regionType := tc.regionType
			if regionType == "" {
				regionType = configapi.QoSRegionTypeShare
			}
			regions := map[string]region.QoSRegion{
				"region": region.NewQoSRegionBase("region", "share", tc.packageName, regionType, conf, nil, false, false, cache, ms, metrics.DummyMetrics{}),
			}
			if tc.mixedDedicated {
				regions["dedicated"] = region.NewQoSRegionBase("dedicated", "dedicated", "", configapi.QoSRegionTypeDedicated, conf, nil, false, false, cache, ms, metrics.DummyMetrics{})
			}
			ha := NewHeadroomAssemblerCommon(conf, nil, &regions, nil, nil, nil, cache, ms, metrics.DummyMetrics{}).(*HeadroomAssemblerCommon)
			ha.SetReclaimCgroupPaths([]string{"/global"}, map[int][]string{0: {"/numa0"}, 1: {"/numa1"}})
			ha.existingRelativeCgroupPaths = func(p ...string) []string { return p }
			store := mf.(*metric.FakeMetricsFetcher)
			now := time.Now()
			for _, set := range masks {
				for _, id := range set.ToSliceInt() {
					usage := .5
					if tc.zeroSupply {
						usage = 1
					}
					store.SetCPUMetric(id, pkgconsts.MetricCPUUsageRatio, utilmetric.MetricData{Value: usage, Time: &now})
				}
			}
			for _, p := range []string{"/numa0", "/numa1", "/global"} {
				u := .25
				if p == "/global" {
					u = .5
				}
				if tc.zeroSupply {
					u = 0
				}
				quota := -1.0
				if tc.quota > 0 {
					quota = tc.quota * 100000
				}
				store.SetCgroupMetric(p, pkgconsts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: u, Time: &now})
				store.SetCgroupMetric(p, pkgconsts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: quota, Time: &now})
				store.SetCgroupMetric(p, pkgconsts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: 100000, Time: &now})
			}
			total, numa, err := ha.GetHeadroom(d)
			require.NoError(t, err)
			require.Len(t, numa, len(tc.wantNUMAMilli))
			var wantTotal, gotTotal int64
			for id, want := range tc.wantNUMAMilli {
				got := numa[id]
				require.Equal(t, want, got.MilliValue(), "NUMA %d", id)
				wantTotal += want
				gotTotal += got.MilliValue()
			}
			require.Equal(t, wantTotal, total.MilliValue())
			require.Equal(t, gotTotal, total.MilliValue())
			pool, ok := cache.GetPoolInfo(commonstate.PoolNameReclaim)
			require.True(t, ok)
			require.Equal(t, masks, pool.TopologyAwareAssignments)
		})
	}
}

func TestSharedOverlapHeadroomIntegerSupplyPreservesRemainder(t *testing.T) {
	t.Parallel()
	conf := generateTestConfiguration(t, t.TempDir(), t.TempDir())
	d := conf.GetDynamicConfiguration()
	d.EnableReclaim = true
	d.AllowSharedCoresOverlapReclaimedCores = true
	d.CPUUtilBasedConfiguration.Enable = false

	mf := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
	cache, err := metacache.NewMetaCacheImp(conf, metricspool.DummyMetricsEmitterPool{}, mf)
	require.NoError(t, err)

	cpuTopology, err := machine.GenerateDummyCPUTopology(16, 1, 8)
	require.NoError(t, err)

	masks := types.TopologyAwareAssignment{}
	nodes := make([]info.Node, 0, 8)
	zones := make([]*nodeapi.TopologyZone, 0, 8)
	for i := 0; i < 8; i++ {
		masks[i] = cpuTopology.CPUDetails.CPUsInNUMANodes(i)
		nodes = append(nodes, info.Node{Id: i})
		zones = append(zones, &nodeapi.TopologyZone{
			Type: nodeapi.TopologyTypeNuma,
			Name: string(rune('0' + i)),
			Resources: nodeapi.Resources{
				Allocatable: &v1.ResourceList{consts.ReclaimedResourceMilliCPU: resource.MustParse("10000")},
			},
		})
	}
	require.NoError(t, cache.SetPoolInfo(commonstate.PoolNameReclaim, &types.PoolInfo{
		PoolName:                 commonstate.PoolNameReclaim,
		TopologyAwareAssignments: masks,
	}))
	cnr := &nodeapi.CustomNodeResource{}
	cnr.Status.TopologyZone = []*nodeapi.TopologyZone{{Type: nodeapi.TopologyTypeSocket, Name: "0", Children: zones}}
	ms := &metaserver.MetaServer{
		MetaAgent: &agent.MetaAgent{
			KatalystMachineInfo: &machine.KatalystMachineInfo{
				MachineInfo: &info.MachineInfo{
					NumCores: 16,
					Topology: nodes,
				},
				CPUTopology: cpuTopology,
			},
			CNRFetcher:     &metaservercnr.CNRFetcherStub{CNR: cnr},
			PodFetcher:     &pod.PodFetcherStub{},
			MetricsFetcher: mf,
		},
	}
	regions := map[string]region.QoSRegion{
		"region": region.NewQoSRegionBase("region", "share", "", configapi.QoSRegionTypeShare, conf, nil, false, false, cache, ms, metrics.DummyMetrics{}),
	}
	ha := NewHeadroomAssemblerCommon(conf, nil, &regions, nil, nil, nil, cache, ms, metrics.DummyMetrics{}).(*HeadroomAssemblerCommon)
	ha.SetReclaimCgroupPaths([]string{"/global"}, map[int][]string{})
	ha.existingRelativeCgroupPaths = func(p ...string) []string { return p }
	store := mf.(*metric.FakeMetricsFetcher)
	now := time.Now()
	// 16 CPUs at usage 0.5625 => supply 16 * (1 - 0.5625) = 7.0 across 8 NUMAs.
	for i := 0; i < 16; i++ {
		store.SetCPUMetric(i, pkgconsts.MetricCPUUsageRatio, utilmetric.MetricData{Value: 0.5625, Time: &now})
	}
	store.SetCgroupMetric("/global", pkgconsts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: 0, Time: &now})
	store.SetCgroupMetric("/global", pkgconsts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: -1, Time: &now})
	store.SetCgroupMetric("/global", pkgconsts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: 100000, Time: &now})

	total, numa, err := ha.GetHeadroom(d)
	require.NoError(t, err)
	require.Equal(t, int64(7), total.Value())
	ones := 0
	for i := 0; i < 8; i++ {
		q := numa[i]
		v := q.Value()
		require.True(t, v == 0 || v == 1, "NUMA %d got %d", i, v)
		if v == 1 {
			ones++
		}
	}
	require.Equal(t, 7, ones)
}
