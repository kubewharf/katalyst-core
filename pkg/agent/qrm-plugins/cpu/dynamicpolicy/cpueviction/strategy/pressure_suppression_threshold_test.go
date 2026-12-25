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

package strategy

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	resourcepluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"
	maputil "k8s.io/kubernetes/pkg/util/maps"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	evictionpluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	qrmstate "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/config"
	pkgconsts "github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
)

const (
	testSuppressionUsageRingSize   = 3
	testSuppressionUsagePercentage = 0.5
	testSuppressionSoftRate        = 5
	testSuppressionSoftUsage       = 0.8
	testSuppressionHardRate        = 10
	testSuppressionHardUsage       = 0.01
)

// reclaimPoolCPUSet is the cpuset of the reclaim pool in the tests, 10 cpus in total.
var reclaimPoolCPUSet = machine.MustParse("1,3-6,9,11-14")

// makeSuppressionUsageCPUPressureEvictionConf returns a configuration with the suppression
// pressure eviction channel enabled (independent from the GetEvictPods path).
func makeSuppressionUsageCPUPressureEvictionConf() *config.Configuration {
	conf := config.NewConfiguration()
	conf.ReclaimRelativeRootCgroupPath = "test"

	supConf := &conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.SuppressionUsageCPUPressureEvictionConfiguration
	supConf.EnableSuppressionUsageEviction = true
	supConf.SyncPeriod = 15
	supConf.MetricRingSize = testSuppressionUsageRingSize
	supConf.ThresholdMetPercentage = testSuppressionUsagePercentage
	supConf.SoftSuppressionRateThreshold = testSuppressionSoftRate
	supConf.SoftCPUUsageThreshold = testSuppressionSoftUsage
	supConf.HardSuppressionRateThreshold = testSuppressionHardRate
	supConf.HardCPUUsageThreshold = testSuppressionHardUsage
	supConf.GracePeriod = 30

	// cap per-pod suppression tolerance rate at 20, matching the shared
	// getPodToleranceRate helper used by the GetTopEvictionPods channel.
	conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.MaxSuppressionToleranceRate = 20
	return conf
}

// makeSuppressionReclaimAllocation returns a reclaim pod allocation info with
// the given request cores and suppression tolerance rate annotation.
func makeSuppressionReclaimAllocation(podUID, podName string, requestCores float64, toleranceRate string) *qrmstate.AllocationInfo {
	return &qrmstate.AllocationInfo{
		AllocationMeta: commonstate.AllocationMeta{
			PodUid:         podUID,
			PodNamespace:   podName,
			PodName:        podName,
			ContainerName:  podName,
			ContainerType:  resourcepluginapi.ContainerType_MAIN.String(),
			ContainerIndex: 0,
			OwnerPoolName:  commonstate.PoolNameReclaim,
			Labels: map[string]string{
				apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelReclaimedCores,
			},
			Annotations: map[string]string{
				apiconsts.PodAnnotationQoSLevelKey:       apiconsts.PodAnnotationQoSLevelReclaimedCores,
				apiconsts.PodAnnotationCPUEnhancementKey: `{"suppression_tolerance_rate": "` + toleranceRate + `"}`,
			},
			QoSLevel: apiconsts.PodAnnotationQoSLevelReclaimedCores,
		},
		RampUp:                   false,
		AllocationResult:         reclaimPoolCPUSet,
		OriginalAllocationResult: reclaimPoolCPUSet,
		TopologyAwareAssignments: map[int]machine.CPUSet{
			0: machine.NewCPUSet(1, 9),
			1: machine.NewCPUSet(3, 11),
			2: machine.NewCPUSet(4, 5, 11, 12),
			3: machine.NewCPUSet(6, 14),
		},
		OriginalTopologyAwareAssignments: map[int]machine.CPUSet{
			0: machine.NewCPUSet(1, 9),
			1: machine.NewCPUSet(3, 11),
			2: machine.NewCPUSet(4, 5, 11, 12),
			3: machine.NewCPUSet(6, 14),
		},
		RequestQuantity: requestCores,
	}
}

// makeSuppressionReclaimPod builds a pod object from the allocation info.
func makeSuppressionReclaimPod(entry *qrmstate.AllocationInfo) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:         types.UID(entry.PodUid),
			Name:        entry.PodName,
			Namespace:   entry.PodNamespace,
			Annotations: maputil.CopySS(entry.Annotations),
			Labels:      maputil.CopySS(entry.Labels),
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name: entry.ContainerName,
					Resources: v1.ResourceRequirements{
						Requests: v1.ResourceList{
							apiconsts.ReclaimedResourceMilliCPU: *resource.NewQuantity(int64(entry.RequestQuantity*1000), resource.DecimalSI),
						},
						Limits: v1.ResourceList{
							apiconsts.ReclaimedResourceMilliCPU: *resource.NewQuantity(int64(entry.RequestQuantity*1000), resource.DecimalSI),
						},
					},
				},
			},
		},
	}
}

// setupSuppressionUsageCPUPressureEvictionPlugin builds the plugin with the given pods and
// the reclaim pool allocation, and returns the plugin, the metrics store and
// the pod entries.
func setupSuppressionUsageCPUPressureEvictionPlugin(t *testing.T, conf *config.Configuration, podEntries ...*qrmstate.AllocationInfo,
) (*CPUPressureSuppression, *metric.FakeMetricsFetcher, []*qrmstate.AllocationInfo) {
	t.Helper()

	cpuTopology, err := machine.GenerateDummyCPUTopology(16, 2, 4)
	require.NoError(t, err)

	pods := make([]*v1.Pod, 0, len(podEntries))
	for _, entry := range podEntries {
		pods = append(pods, makeSuppressionReclaimPod(entry))
	}

	metricsFetcher := metric.NewFakeMetricsFetcher(metrics.DummyMetrics{})
	store := metricsFetcher.(*metric.FakeMetricsFetcher)

	metaServer := makeMetaServerWithPodList(metricsFetcher, cpuTopology, pods)
	stateImpl, err := makeState(cpuTopology)
	require.NoError(t, err)

	plugin, err := NewCPUPressureSuppressionEviction(metrics.DummyMetrics{}, metaServer, conf, stateImpl)
	require.NoError(t, err)
	require.NotNil(t, plugin)

	p := plugin.(*CPUPressureSuppression)
	p.state = stateImpl
	p.reclaimRelativeRootCgroupPaths = []string{"test"}
	p.existingRelativeCgroupPaths = func(paths ...string) []string { return paths }
	stateImpl.SetAllowSharedCoresOverlapReclaimedCores(true, false)

	poolEntry := &qrmstate.AllocationInfo{
		AllocationMeta:           commonstate.GenerateGenericPoolAllocationMeta(commonstate.PoolNameReclaim),
		AllocationResult:         reclaimPoolCPUSet,
		OriginalAllocationResult: reclaimPoolCPUSet,
		TopologyAwareAssignments: map[int]machine.CPUSet{
			0: machine.NewCPUSet(1, 9),
			1: machine.NewCPUSet(3, 11),
			2: machine.NewCPUSet(4, 5, 11, 12),
			3: machine.NewCPUSet(6, 14),
		},
		OriginalTopologyAwareAssignments: map[int]machine.CPUSet{
			0: machine.NewCPUSet(1, 9),
			1: machine.NewCPUSet(3, 11),
			2: machine.NewCPUSet(4, 5, 11, 12),
			3: machine.NewCPUSet(6, 14),
		},
	}
	stateImpl.SetAllocationInfo(commonstate.PoolNameReclaim, "", poolEntry, true)
	for _, entry := range podEntries {
		stateImpl.SetAllocationInfo(entry.PodUid, entry.ContainerName, entry, true)
	}

	return p, store, podEntries
}

// setReclaimPoolMetrics sets the pool cpu usage ratio and the reclaim cgroup
// metrics used by helper.GetReclaimMetrics.
func setReclaimPoolMetrics(store *metric.FakeMetricsFetcher, now time.Time, cgroupUsage, cfsQuota float64) {
	for _, cpuID := range reclaimPoolCPUSet.ToSliceNoSortInt() {
		store.SetCPUMetric(cpuID, pkgconsts.MetricCPUUsageRatio, utilmetric.MetricData{Value: 0.5, Time: &now})
	}
	store.SetCgroupMetric("test", pkgconsts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: cgroupUsage, Time: &now})
	store.SetCgroupMetric("test", pkgconsts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: cfsQuota, Time: &now})
	store.SetCgroupMetric("test", pkgconsts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: 1000, Time: &now})
}

// runSuppressionUsageSyncs runs sync enough times to fill the metric ring.
func runSuppressionUsageSyncs(p *CPUPressureSuppression, times int) {
	for i := 0; i < times; i++ {
		p.sync(context.TODO())
		time.Sleep(time.Millisecond)
	}
}

func TestCPUPressureSuppression_ThresholdMet_Disabled(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.SuppressionUsageCPUPressureEvictionConfiguration.EnableSuppressionUsageEviction = false

	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry)
	setReclaimPoolMetrics(store, time.Now(), 8, 1000)

	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_NOT_MET, resp.MetType)

	topResp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(pod1Entry)},
		TopN:       1,
	})
	require.NoError(t, err)
	assert.Empty(t, topResp.TargetPods)
}

func TestCPUPressureSuppression_ThresholdMet_Debounce(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry)

	// pool cpu usage ratio 0.5 on 10 cpus, cgroup usage 8 with quota 1000/1000,
	// supply = min(max(10-5,0)+8, 1) = 1, rate = 19/1 = 19, usage ratio = 8/1 = 8.
	setReclaimPoolMetrics(store, time.Now(), 8, 1000)

	// only one sample pushed, 1/3 < 0.5, not sustained yet
	runSuppressionUsageSyncs(p, 1)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}

func TestCPUPressureSuppression_ThresholdMet_SoftAndHard(t *testing.T) {
	t.Parallel()

	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
	pod2Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-2", 4, "1.2")

	tests := []struct {
		name          string
		cgroupUsage   float64
		cfsQuota      float64
		wantMetType   evictionpluginapi.ThresholdMetType
		wantThreshold float64
	}{
		{
			name:          "soft met",
			cgroupUsage:   8,
			cfsQuota:      2000,
			wantMetType:   evictionpluginapi.ThresholdMetType_SOFT_MET,
			wantThreshold: testSuppressionSoftRate,
		},
		{
			name:          "hard met",
			cgroupUsage:   8,
			cfsQuota:      1000,
			wantMetType:   evictionpluginapi.ThresholdMetType_HARD_MET,
			wantThreshold: testSuppressionHardRate,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conf := makeSuppressionUsageCPUPressureEvictionConf()
			p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry, pod2Entry)

			// supply = min(max(10-5,0)+8, quota/1000)
			//   quota 2000 -> supply 2, rate = 19/2 = 9.5 (soft over, hard not)
			//   quota 1000 -> supply 1, rate = 19/1 = 19 (soft and hard over)
			setReclaimPoolMetrics(store, time.Now(), tt.cgroupUsage, tt.cfsQuota)
			runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

			resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantMetType, resp.MetType)
			assert.Equal(t, tt.wantThreshold, resp.ThresholdValue)
			assert.Greater(t, resp.ObservedValue, tt.wantThreshold)
			assert.Equal(t, evictionScopeSuppressionUsage, resp.EvictionScope)
			assert.Nil(t, resp.Condition)
		})
	}
}

func TestCPUPressureSuppression_ThresholdMet_DualGate(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	// both pods request 30 cores, total 60
	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 30, "1.2")
	pod2Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-2", 30, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry, pod2Entry)

	// supply = min(max(10-5,0)+5, 20) = 10, rate = 60/10 = 6 (> soft rate, < hard rate),
	// usage ratio = 5/10 = 0.5 (< soft usage gate): the AND condition is not met
	setReclaimPoolMetrics(store, time.Now(), 5, 20000)
	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}

func TestCPUPressureSuppression_GetTopEvictionPods(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		setContainerMetric func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo)
		setTolerance       bool
		topN               uint64
		wantTargetPods     []string
	}{
		{
			name: "top1 by actual cpu usage descending",
			setContainerMetric: func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo) {
				store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 3, Time: &now})
				store.SetContainerMetric(pod2Entry.PodUid, pod2Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 6, Time: &now})
			},
			topN:           1,
			wantTargetPods: []string{"pod-2"},
		},
		{
			name: "topN zero returns top1 as soft candidate",
			setContainerMetric: func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo) {
				store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 3, Time: &now})
				store.SetContainerMetric(pod2Entry.PodUid, pod2Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 6, Time: &now})
			},
			topN:           0,
			wantTargetPods: []string{"pod-2"},
		},
		{
			name: "topN larger than candidates returns all",
			setContainerMetric: func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo) {
				store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 3, Time: &now})
				store.SetContainerMetric(pod2Entry.PodUid, pod2Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 6, Time: &now})
			},
			topN:           5,
			wantTargetPods: []string{"pod-2", "pod-1"},
		},
		{
			name: "idle pod ranks last and is not picked under top1",
			setContainerMetric: func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo) {
				store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 0, Time: &now})
				store.SetContainerMetric(pod2Entry.PodUid, pod2Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 6, Time: &now})
			},
			topN:           1,
			wantTargetPods: []string{"pod-2"},
		},
		{
			name: "high tolerance pod excluded",
			setContainerMetric: func(store *metric.FakeMetricsFetcher, now time.Time, pod1Entry, pod2Entry *qrmstate.AllocationInfo) {
				store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 3, Time: &now})
				store.SetContainerMetric(pod2Entry.PodUid, pod2Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 6, Time: &now})
			},
			setTolerance:   true,
			topN:           1,
			wantTargetPods: []string{"pod-1"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conf := makeSuppressionUsageCPUPressureEvictionConf()
			pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
			pod2Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-2", 4, "1.2")
			if tt.setTolerance {
				// raise pod2's tolerance above the group rate
				pod2Entry.Annotations[apiconsts.PodAnnotationCPUEnhancementKey] = `{"suppression_tolerance_rate": "100"}`
			}

			p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry, pod2Entry)

			// hard met: supply 1, rate 19
			now := time.Now()
			setReclaimPoolMetrics(store, now, 8, 1000)
			tt.setContainerMetric(store, now, pod1Entry, pod2Entry)
			runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

			metResp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
			require.NoError(t, err)
			assert.Equal(t, evictionpluginapi.ThresholdMetType_HARD_MET, metResp.MetType)

			resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
				ActivePods: []*v1.Pod{makeSuppressionReclaimPod(pod1Entry), makeSuppressionReclaimPod(pod2Entry)},
				TopN:       tt.topN,
			})
			require.NoError(t, err)

			gotPods := make([]string, 0, len(resp.TargetPods))
			for _, pod := range resp.TargetPods {
				gotPods = append(gotPods, pod.Name)
			}
			assert.Equal(t, tt.wantTargetPods, gotPods)
			require.NotNil(t, resp.DeletionOptions)
			assert.Equal(t, int64(30), resp.DeletionOptions.GracePeriodSeconds)
		})
	}
}

func TestCPUPressureSuppression_GetTopEvictionPods_NoDeletionOptions(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.SuppressionUsageCPUPressureEvictionConfiguration.GracePeriod = -1

	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry)

	now := time.Now()
	setReclaimPoolMetrics(store, now, 8, 1000)
	store.SetContainerMetric(pod1Entry.PodUid, pod1Entry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 3, Time: &now})
	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(pod1Entry)},
		TopN:       1,
	})
	require.NoError(t, err)
	assert.Len(t, resp.TargetPods, 1)
	assert.Nil(t, resp.DeletionOptions)
}

func TestCPUPressureSuppression_OverStatsSeverityOrder(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	p, _, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf)

	// group -1 (non actual numa binding): rate 6 (> soft 5, < hard 10) with
	// usage 1 (> soft 0.8) -> soft over only
	// group 0 (actual numa binding): rate 15 (> hard 10) with usage 0.5
	// (> hard 0.01, < soft 0.8) -> hard over
	for i := 0; i < testSuppressionUsageRingSize; i++ {
		p.metricsHistory.PushNuma(nonNUMABindingGroupID, map[string]float64{
			metricNameSuppressionRate:       6,
			metricNameSuppressionUsageRatio: 1,
		})
		p.metricsHistory.PushNuma(0, map[string]float64{
			metricNameSuppressionRate:       15,
			metricNameSuppressionUsageRatio: 0.5,
		})
		// the metric ring dedups pushes with the same timestamp, so separate each
		// iteration to make every sample land in the ring
		time.Sleep(time.Millisecond)
	}

	p.updateSuppressionOverStats()
	require.Len(t, p.suppressionOverStats, 2)
	// the hard over group is first
	assert.Equal(t, 0, p.suppressionOverStats[0].GroupID)
	assert.True(t, p.suppressionOverStats[0].IsHardOver)
	assert.Equal(t, nonNUMABindingGroupID, p.suppressionOverStats[1].GroupID)
	assert.True(t, p.suppressionOverStats[1].IsSoftOver)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_HARD_MET, resp.MetType)
	assert.Equal(t, float64(testSuppressionHardRate), resp.ThresholdValue)
	assert.Equal(t, 15.0, resp.ObservedValue)
}

// TestCPUPressureSuppression_StaggeredNotMet makes sure a staggered over cannot
// pass: samples where only the rate exceeds its threshold and samples where
// only the usage ratio exceeds its threshold never co-occur in one sample, so
// the joint per-sample check reports NOT_MET instead of combining counts across
// the ring.
func TestCPUPressureSuppression_StaggeredNotMet(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	p, _, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf)

	for i := 0; i < testSuppressionUsageRingSize; i++ {
		if i < 2 {
			// rate over the hard threshold, but usage below even the hard gate
			p.metricsHistory.PushNuma(nonNUMABindingGroupID, map[string]float64{
				metricNameSuppressionRate:       20,
				metricNameSuppressionUsageRatio: 0.001,
			})
		} else {
			// usage over the soft threshold, but rate below the soft gate
			p.metricsHistory.PushNuma(nonNUMABindingGroupID, map[string]float64{
				metricNameSuppressionRate:       1,
				metricNameSuppressionUsageRatio: 0.9,
			})
		}
		time.Sleep(time.Millisecond)
	}

	p.updateSuppressionOverStats()
	assert.Empty(t, p.suppressionOverStats)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_NOT_MET, resp.MetType)
}

// TestCPUPressureSuppression_GetTopEvictionPods_RealtimeRateBelowThreshold marks a
// hard-over group from sustained history, but the real-time suppression rate
// falls back below the hard gate, so the group is skipped and no pod returns.
func TestCPUPressureSuppression_GetTopEvictionPods_RealtimeRateBelowThreshold(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 0.5, "20")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry)

	p.suppressionOverStats = []SuppressionOverStat{{
		GroupID:    nonNUMABindingGroupID,
		IsHardOver: true,
	}}
	setReclaimPoolMetrics(store, time.Now(), 8, 1000)

	resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(pod1Entry)},
		TopN:       1,
	})
	require.NoError(t, err)
	assert.Empty(t, resp.TargetPods)
	assert.Nil(t, resp.DeletionOptions)
}

// TestCPUPressureSuppression_GetTopEvictionPods_ReclaimMetricsError leaves the
// reclaim cgroup metrics unset so GetReclaimMetrics errors out; the error must
// propagate instead of being silently skipped or falling back to stale stats.
func TestCPUPressureSuppression_GetTopEvictionPods_ReclaimMetricsError(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	pod1Entry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "20")
	p, _, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, pod1Entry)

	p.suppressionOverStats = []SuppressionOverStat{{
		GroupID:    nonNUMABindingGroupID,
		IsHardOver: true,
	}}

	_, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(pod1Entry)},
		TopN:       1,
	})
	require.Error(t, err)
}

// TestCPUPressureSuppression_PrepareSuppressionSync_InvalidConfig makes sure
// prepareSuppressionSync rejects a malformed dynamic config instead of applying
// it: an out-of-range ThresholdMetPercentage, a hard suppression rate below the
// soft one, a negative rate threshold, or a CPU usage ratio outside [0, 1].
func TestCPUPressureSuppression_PrepareSuppressionSync_InvalidConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(c *SuppressionUsageCPUPressureEvictionConfig)
		wantError bool
	}{
		{
			name: "zero threshold met percentage rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.ThresholdMetPercentage = 0
			},
			wantError: true,
		},
		{
			name: "over-one threshold met percentage rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.ThresholdMetPercentage = 1.5
			},
			wantError: true,
		},
		{
			name: "hard suppression rate below soft rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.SoftSuppressionRateThreshold = testSuppressionHardRate
				c.HardSuppressionRateThreshold = testSuppressionSoftRate
			},
			wantError: true,
		},
		{
			name: "negative suppression rate rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.SoftSuppressionRateThreshold = -1
			},
			wantError: true,
		},
		{
			name: "usage ratio outside [0,1] rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.SoftCPUUsageThreshold = 1.5
			},
			wantError: true,
		},
		{
			name: "threshold met percentage NaN rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.ThresholdMetPercentage = math.NaN()
			},
			wantError: true,
		},
		{
			name: "suppression rate +Inf rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.HardSuppressionRateThreshold = math.Inf(1)
			},
			wantError: true,
		},
		{
			name: "usage ratio -Inf rejected",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
				c.HardCPUUsageThreshold = math.Inf(-1)
			},
			wantError: true,
		},
		{
			name: "valid config passes",
			mutate: func(c *SuppressionUsageCPUPressureEvictionConfig) {
			},
			wantError: false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conf := makeSuppressionUsageCPUPressureEvictionConf()
			p, _, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf)
			tt.mutate(p.suppressionUsageCPUPressureEvictionConfig)

			_, _, _, err := p.prepareSuppressionSync(context.TODO(), p.suppressionUsageCPUPressureEvictionConfig)
			if tt.wantError {
				require.Error(t, err)
				assert.Empty(t, p.suppressionOverStats)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCPUPressureSuppression_GetSyncPeriod(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	p, _, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf)

	p.suppressionUsageCPUPressureEvictionConfig.SyncPeriod = 0
	assert.Equal(t, time.Duration(defaultSuppressionUsageSyncPeriodSeconds)*time.Second, p.getSyncPeriod())

	p.suppressionUsageCPUPressureEvictionConfig.SyncPeriod = 5
	assert.Equal(t, 5*time.Second, p.getSyncPeriod())

	// dynamic config update is picked up on subsequent syncs
	conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.SuppressionUsageCPUPressureEvictionConfiguration.SyncPeriod = 2
	p.sync(context.TODO())
	assert.Equal(t, 2*time.Second, p.getSyncPeriod())
}

func TestCPUPressureSuppression_TerminalPodsExcludedFromSampling(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	activeEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "active-pod", 6, "1.2")
	terminalEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "terminal-pod", 20, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, activeEntry, terminalEntry)

	activePod := makeSuppressionReclaimPod(activeEntry)
	terminalPod := makeSuppressionReclaimPod(terminalEntry)
	terminalPod.Status.Phase = v1.PodSucceeded
	p.metaServer = makeMetaServerWithPodList(store, p.metaServer.CPUTopology, []*v1.Pod{activePod, terminalPod})

	// supply = 1 (quota 1000/1000), usage = 0.9:
	//   active only -> rate = 6/1 = 6 (soft met only, not hard met)
	//   if terminal pod were included -> rate = 26/1 = 26 (hard met)
	setReclaimPoolMetrics(store, time.Now(), 0.9, 1000)
	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	resp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_SOFT_MET, resp.MetType)
	assert.InDelta(t, 6.0, resp.ObservedValue, 1e-9)
}

func TestCPUPressureSuppression_ProtectedPodCountedInLiveDemandOnly(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	protectedEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "protected-pod", 9, "1.2")
	eligibleEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "eligible-pod", 6, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, protectedEntry, eligibleEntry)

	now := time.Now()
	// supply = 1 (quota 1000/1000), usage = 0.9, total demand = 15 (hard met)
	setReclaimPoolMetrics(store, now, 0.9, 1000)
	store.SetContainerMetric(eligibleEntry.PodUid, eligibleEntry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 0.5, Time: &now})
	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	metResp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_HARD_MET, metResp.MetType)

	// EvictionManager strips skip-eviction protected pods before passing ActivePods.
	// Group demand must still include protected-pod (rate 15 > hard 10), while
	// only eligible-pod can be returned.
	eligiblePod := makeSuppressionReclaimPod(eligibleEntry)
	resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{eligiblePod},
		TopN:       1,
	})
	require.NoError(t, err)
	require.Len(t, resp.TargetPods, 1)
	assert.Equal(t, eligiblePod.Name, resp.TargetPods[0].Name)
}

func TestCPUPressureSuppression_HardDecisionDoesNotFallbackToSoftGroup(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	// group 0 pod has tolerance higher than live rate -> ineligible
	hardGroupEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "hard-pod", 15, "100")
	hardGroupEntry.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = "0"
	// group -1 pod is eligible, but group -1 is soft-only
	softGroupEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "soft-pod", 15, "1.2")

	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, hardGroupEntry, softGroupEntry)
	p.numaBindingReclaimRelativeRootCgroupPaths = map[int][]string{0: {"numa-0"}}

	now := time.Now()
	setReclaimPoolMetrics(store, now, 8, 1000)
	store.SetCgroupMetric("numa-0", pkgconsts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: 8, Time: &now})
	store.SetCgroupMetric("numa-0", pkgconsts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: 1000, Time: &now})
	store.SetCgroupMetric("numa-0", pkgconsts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: 1000, Time: &now})
	store.SetContainerMetric(hardGroupEntry.PodUid, hardGroupEntry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 2, Time: &now})
	store.SetContainerMetric(softGroupEntry.PodUid, softGroupEntry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 2, Time: &now})

	p.suppressionOverStats = []SuppressionOverStat{
		{GroupID: 0, RateAvg: 15, UsageRatioAvg: 8, IsHardOver: true, IsSoftOver: true},
		{GroupID: nonNUMABindingGroupID, RateAvg: 8, UsageRatioAvg: 1, IsHardOver: false, IsSoftOver: true},
	}

	metResp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_HARD_MET, metResp.MetType)

	resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(hardGroupEntry), makeSuppressionReclaimPod(softGroupEntry)},
		TopN:       1,
	})
	require.NoError(t, err)
	assert.Empty(t, resp.TargetPods)
}

func TestCPUPressureSuppression_IsolatesGroupMetricFailureWithinTier(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	failedGroupEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "failed-pod", 15, "1.2")
	failedGroupEntry.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = "0"
	healthyGroupEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "healthy-pod", 15, "1.2")

	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, failedGroupEntry, healthyGroupEntry)
	p.numaBindingReclaimRelativeRootCgroupPaths = map[int][]string{0: {"missing-numa-0"}}

	now := time.Now()
	// only non-NUMA group ("test") has valid metrics; missing-numa-0 errors
	setReclaimPoolMetrics(store, now, 8, 1000)
	store.SetContainerMetric(healthyGroupEntry.PodUid, healthyGroupEntry.ContainerName, pkgconsts.MetricCPUUsageContainer, utilmetric.MetricData{Value: 2, Time: &now})

	p.suppressionOverStats = []SuppressionOverStat{
		{GroupID: 0, RateAvg: 20, UsageRatioAvg: 8, IsHardOver: true, IsSoftOver: true},
		{GroupID: nonNUMABindingGroupID, RateAvg: 15, UsageRatioAvg: 8, IsHardOver: true, IsSoftOver: true},
	}

	resp, err := p.GetTopEvictionPods(context.TODO(), &evictionpluginapi.GetTopEvictionPodsRequest{
		ActivePods: []*v1.Pod{makeSuppressionReclaimPod(failedGroupEntry), makeSuppressionReclaimPod(healthyGroupEntry)},
		TopN:       1,
	})
	require.NoError(t, err)
	require.Len(t, resp.TargetPods, 1)
	assert.Equal(t, healthyGroupEntry.PodName, resp.TargetPods[0].Name)
}

func TestCPUPressureSuppression_ConfigRejectionResetsMetricsHistory(t *testing.T) {
	t.Parallel()

	conf := makeSuppressionUsageCPUPressureEvictionConf()
	podEntry := makeSuppressionReclaimAllocation(string(uuid.NewUUID()), "pod-1", 15, "1.2")
	p, store, _ := setupSuppressionUsageCPUPressureEvictionPlugin(t, conf, podEntry)

	setReclaimPoolMetrics(store, time.Now(), 8, 1000)
	runSuppressionUsageSyncs(p, testSuppressionUsageRingSize)

	metResp, err := p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	require.Equal(t, evictionpluginapi.ThresholdMetType_HARD_MET, metResp.MetType)

	// reject an invalid dynamic config: both over stats and buffered samples must be cleared.
	supConf := &conf.GetDynamicConfiguration().CPUPressureEvictionConfiguration.SuppressionUsageCPUPressureEvictionConfiguration
	supConf.SoftCPUUsageThreshold = math.NaN()
	p.sync(context.TODO())
	assert.Empty(t, p.suppressionOverStats)
	assert.Empty(t, p.metricsHistory.Inner)

	// restore valid config and push one fresh sample (1/3 < 0.5): must NOT
	// combine with pre-rejection samples to re-trigger HARD_MET.
	supConf.SoftCPUUsageThreshold = testSuppressionSoftUsage
	runSuppressionUsageSyncs(p, 1)
	metResp, err = p.ThresholdMet(context.TODO(), &evictionpluginapi.GetThresholdMetRequest{})
	require.NoError(t, err)
	assert.Equal(t, evictionpluginapi.ThresholdMetType_NOT_MET, metResp.MetType)
}
