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

package evictionmanager

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"

	"github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	endpointpkg "github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/endpoint"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/podkiller"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/record"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	metaserveragent "github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/cnr"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/credential"
	"github.com/kubewharf/katalyst-core/pkg/util/credential/authorization"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

type recordingManagerKiller struct {
	name  string
	calls int
}

func (r *recordingManagerKiller) Name() string {
	return r.name
}

func (r *recordingManagerKiller) Evict(_ context.Context, _ *v1.Pod, _ int64, _, _ string) error {
	r.calls++
	return nil
}

type highPriorityManagerRule struct {
	killer podkiller.Killer
}

func (r highPriorityManagerRule) Name() string { return "high-priority-rule" }

func (r highPriorityManagerRule) Priority() int { return podkiller.KillerRulePriorityQoS + 1 }

func (r highPriorityManagerRule) Match(pod *v1.Pod) (bool, podkiller.Killer) {
	return pod != nil && pod.Annotations["high-priority-rule"] == "true", r.killer
}

var (
	evictionManagerSyncPeriod = 10 * time.Second
	pods                      = []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-1",
				UID:  "pod-1",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-2",
				UID:  "pod-2",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-3",
				UID:  "pod-3",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-4",
				UID:  "pod-4",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-5",
				UID:  "pod-5",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
	}
)

type recordingMetricEmitter struct {
	key      string
	val      int64
	emitType metrics.MetricTypeName
	tags     []metrics.MetricTag
}

func (r *recordingMetricEmitter) StoreInt64(key string, val int64, emitType metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	r.key = key
	r.val = val
	r.emitType = emitType
	r.tags = append([]metrics.MetricTag(nil), tags...)
	return nil
}

func (r *recordingMetricEmitter) StoreFloat64(_ string, _ float64, _ metrics.MetricTypeName, _ ...metrics.MetricTag) error {
	return nil
}

func (r *recordingMetricEmitter) WithTags(unit string, commonTags ...metrics.MetricTag) metrics.MetricEmitter {
	wrapper := &metrics.MetricTagWrapper{MetricEmitter: r}
	return wrapper.WithTags(unit, commonTags...)
}

func (r *recordingMetricEmitter) Run(_ context.Context) {}

func metricTagsToMap(tags []metrics.MetricTag) map[string]string {
	res := make(map[string]string, len(tags))
	for _, tag := range tags {
		res[tag.Key] = tag.Val
	}
	return res
}

func makeConf() *config.Configuration {
	conf := config.NewConfiguration()
	conf.EvictionManagerSyncPeriod = evictionManagerSyncPeriod
	conf.GetDynamicConfiguration().MemoryPressureEvictionConfiguration.GracePeriod = eviction.DefaultGracePeriod
	conf.PodKiller = consts.KillerNameEvictionKiller
	conf.GenericConfiguration.AuthConfiguration.AuthType = credential.AuthTypeInsecure
	conf.GenericConfiguration.AuthConfiguration.AccessControlType = authorization.AccessControlTypeInsecure
	conf.HostPathNotifierRootPath = "/opt/katalyst"

	return conf
}

func makeMetaServer() *metaserver.MetaServer {
	return &metaserver.MetaServer{
		MetaAgent: &metaserveragent.MetaAgent{
			PodFetcher: &pod.PodFetcherStub{PodList: pods},
		},
	}
}

type pluginSkeleton struct{}

func (p *pluginSkeleton) Start() {
}

func (p *pluginSkeleton) Stop() {
}

func (p *pluginSkeleton) IsStopped() bool {
	return false
}

func (p *pluginSkeleton) StopGracePeriodExpired() bool {
	return false
}

type plugin1 struct {
	pluginSkeleton
}

func (p *plugin1) ThresholdMet(_ context.Context, _ *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	return &pluginapi.ThresholdMetResponse{
		MetType: pluginapi.ThresholdMetType_NOT_MET,
	}, nil
}

func (p *plugin1) GetTopEvictionPods(_ context.Context, _ *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	return &pluginapi.GetTopEvictionPodsResponse{}, nil
}

func (p *plugin1) GetEvictPods(_ context.Context, _ *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	return &pluginapi.GetEvictPodsResponse{
		EvictPods: []*pluginapi.EvictPod{
			{
				Pod: &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-1",
						UID:  "pod-1",
					},
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
					},
				},
				ForceEvict: false,
			},
			{
				Pod: &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-2",
						UID:  "pod-2",
					},
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
					},
				},
				ForceEvict: true,
			},
			{
				Pod: &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-5",
						UID:  "pod-5",
					},
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
					},
				},
				ForceEvict: false,
			},
		},
	}, nil
}

type plugin2 struct {
	pluginSkeleton
}

func (p plugin2) ThresholdMet(_ context.Context, _ *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	return &pluginapi.ThresholdMetResponse{
		MetType:            pluginapi.ThresholdMetType_HARD_MET,
		ThresholdValue:     0.8,
		ObservedValue:      0.9,
		ThresholdOperator:  pluginapi.ThresholdOperator_GREATER_THAN,
		EvictionScope:      "plugin2_scope",
		GracePeriodSeconds: -1,
		Condition: &pluginapi.Condition{
			ConditionType: pluginapi.ConditionType_NODE_CONDITION,
			Effects:       []string{"NoSchedule"},
			ConditionName: "diskPressure",
			MetCondition:  true,
		},
	}, nil
}

func (p plugin2) GetTopEvictionPods(_ context.Context, _ *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	return &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-3",
				UID:  "pod-3",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
	}}, nil
}

func (p plugin2) GetEvictPods(_ context.Context, _ *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	return &pluginapi.GetEvictPodsResponse{EvictPods: []*pluginapi.EvictPod{}}, nil
}

type plugin3 struct {
	pluginSkeleton
}

func (p plugin3) ThresholdMet(_ context.Context, _ *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	return &pluginapi.ThresholdMetResponse{
		MetType:            pluginapi.ThresholdMetType_SOFT_MET,
		ThresholdValue:     0.8,
		ObservedValue:      0.9,
		ThresholdOperator:  pluginapi.ThresholdOperator_GREATER_THAN,
		EvictionScope:      "plugin3_scope",
		GracePeriodSeconds: -1,
	}, nil
}

func (p plugin3) GetTopEvictionPods(_ context.Context, _ *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	return &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pod-3",
				UID:  "pod-3",
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
			},
		},
	}}, nil
}

func (p plugin3) GetEvictPods(_ context.Context, _ *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	return &pluginapi.GetEvictPodsResponse{EvictPods: []*pluginapi.EvictPod{}}, nil
}

func makeEvictionManager(t *testing.T) *EvictionManger {
	mgr, err := NewEvictionManager(&client.GenericClientSet{}, nil, makeMetaServer(), metrics.DummyMetrics{}, makeConf())
	assert.NoError(t, err)
	mgr.endpoints = map[string]endpointpkg.Endpoint{
		"plugin1": &plugin1{},
		"plugin2": &plugin2{},
		"plugin3": &plugin3{},
	}

	return mgr
}

func TestEvictionManger_collectEvictionResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		dryrun             []string
		wantSoftEvictPods  sets.String
		wantForceEvictPods sets.String
		wantConditions     sets.String
	}{
		{
			name:   "no dryrun",
			dryrun: []string{},
			wantSoftEvictPods: sets.String{
				"pod-1": sets.Empty{},
				"pod-3": sets.Empty{},
				"pod-5": sets.Empty{},
			},
			wantForceEvictPods: sets.String{
				"pod-2": sets.Empty{},
				"pod-3": sets.Empty{},
			},
			wantConditions: sets.String{
				"diskPressure": sets.Empty{},
			},
		},
		{
			name:   "dryrun plugin1",
			dryrun: []string{"plugin1"},
			wantSoftEvictPods: sets.String{
				"pod-3": sets.Empty{},
			},
			wantForceEvictPods: sets.String{
				"pod-3": sets.Empty{},
			},
			wantConditions: sets.String{
				"diskPressure": sets.Empty{},
			},
		},
		{
			name:   "dryrun plugin2",
			dryrun: []string{"plugin2"},
			wantSoftEvictPods: sets.String{
				"pod-1": sets.Empty{},
				"pod-3": sets.Empty{},
				"pod-5": sets.Empty{},
			},
			wantForceEvictPods: sets.String{
				"pod-2": sets.Empty{},
			},
			wantConditions: sets.String{},
		},
		{
			name:   "dryrun plugin1 & plugin2",
			dryrun: []string{"plugin1", "plugin2"},
			wantSoftEvictPods: sets.String{
				"pod-3": sets.Empty{},
			},
			wantForceEvictPods: sets.String{},
			wantConditions:     sets.String{},
		},
		{
			name:               "dryrun *",
			dryrun:             []string{"*"},
			wantSoftEvictPods:  sets.String{},
			wantForceEvictPods: sets.String{},
			wantConditions:     sets.String{},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mgr := makeEvictionManager(t)
			mgr.conf.GetDynamicConfiguration().DryRun = tt.dryrun

			collector, _ := mgr.collectEvictionResult(context.Background(), pods)
			gotForceEvictPods := sets.String{}
			gotSoftEvictPods := sets.String{}
			gotConditions := sets.String{}
			for _, evictPod := range collector.getForceEvictPods() {
				gotForceEvictPods.Insert(evictPod.Pod.Name)
			}

			for _, evictPod := range collector.getSoftEvictPods() {
				gotSoftEvictPods.Insert(evictPod.Pod.Name)
			}

			for name := range collector.getCurrentConditions() {
				gotConditions.Insert(name)
			}
			assert.Equal(t, tt.wantForceEvictPods, gotForceEvictPods)
			assert.Equal(t, tt.wantSoftEvictPods, gotSoftEvictPods)
			assert.Equal(t, tt.wantConditions, gotConditions)
		})
	}
}

func Test_initializeRuleBasedKiller(t *testing.T) {
	t.Parallel()

	defaultKiller := &recordingManagerKiller{name: "default"}
	qosKiller := &recordingManagerKiller{name: "qos"}
	conf := &config.Configuration{
		GenericConfiguration: &generic.GenericConfiguration{
			QoSConfiguration: generic.NewQoSConfiguration(),
		},
		AgentConfiguration: &agent.AgentConfiguration{
			GenericAgentConfiguration: &agent.GenericAgentConfiguration{
				GenericEvictionConfiguration: &evictionconfig.GenericEvictionConfiguration{
					PodKiller: consts.KillerNameDeletionKiller,
					QoSPodKillers: map[string]string{
						apiconsts.PodAnnotationQoSLevelSharedCores: consts.KillerNameContainerKiller,
					},
				},
			},
			StaticAgentConfiguration: &agent.StaticAgentConfiguration{
				EvictionConfiguration: &evictionconfig.EvictionConfiguration{},
			},
		},
	}
	initializers := map[string]podkiller.InitFunc{
		consts.KillerNameDeletionKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return defaultKiller, nil
		},
		consts.KillerNameContainerKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return qosKiller, nil
		},
	}

	killer, err := initializeRuleBasedKiller(initializers, map[string]podkiller.RuleInitFunc{
		podkiller.KillerRuleNameQoSAware: podkiller.NewQoSAwareRule,
	}, conf, fake.NewSimpleClientset(), &events.FakeRecorder{}, metrics.DummyMetrics{})
	assert.NoError(t, err)
	assert.Equal(t, podkiller.KillerNameRuleBasedKiller, killer.Name())

	err = killer.Evict(context.Background(), &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{
			apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelSharedCores,
		},
	}}, 0, "reason", "plugin")
	assert.NoError(t, err)
	assert.Equal(t, 0, defaultKiller.calls)
	assert.Equal(t, 1, qosKiller.calls)
}

func Test_initializeRuleBasedKillerUsesRegisteredHighPriorityRule(t *testing.T) {
	t.Parallel()

	defaultKiller := &recordingManagerKiller{name: "default"}
	qosKiller := &recordingManagerKiller{name: "qos"}
	highPriorityKiller := &recordingManagerKiller{name: "high-priority"}
	conf := &config.Configuration{
		GenericConfiguration: &generic.GenericConfiguration{
			QoSConfiguration: generic.NewQoSConfiguration(),
		},
		AgentConfiguration: &agent.AgentConfiguration{
			GenericAgentConfiguration: &agent.GenericAgentConfiguration{
				GenericEvictionConfiguration: &evictionconfig.GenericEvictionConfiguration{
					PodKiller: consts.KillerNameDeletionKiller,
					QoSPodKillers: map[string]string{
						apiconsts.PodAnnotationQoSLevelSharedCores: consts.KillerNameContainerKiller,
					},
				},
			},
			StaticAgentConfiguration: &agent.StaticAgentConfiguration{
				EvictionConfiguration: &evictionconfig.EvictionConfiguration{},
			},
		},
	}
	initializers := map[string]podkiller.InitFunc{
		consts.KillerNameDeletionKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return defaultKiller, nil
		},
		consts.KillerNameContainerKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return qosKiller, nil
		},
		highPriorityKiller.Name(): func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return highPriorityKiller, nil
		},
	}

	killer, err := initializeRuleBasedKiller(initializers, map[string]podkiller.RuleInitFunc{
		podkiller.KillerRuleNameQoSAware: podkiller.NewQoSAwareRule,
		"high-priority-rule": func(_ *config.Configuration, factory podkiller.KillerFactory) (podkiller.KillerRule, error) {
			killer, err := factory(highPriorityKiller.Name())
			if err != nil {
				return nil, err
			}
			return highPriorityManagerRule{killer: killer}, nil
		},
	}, conf, fake.NewSimpleClientset(), &events.FakeRecorder{}, metrics.DummyMetrics{})
	assert.NoError(t, err)

	err = killer.Evict(context.Background(), &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{
			apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelSharedCores,
			"high-priority-rule":               "true",
		},
	}}, 0, "reason", "plugin")
	assert.NoError(t, err)
	assert.Equal(t, 0, defaultKiller.calls)
	assert.Equal(t, 0, qosKiller.calls)
	assert.Equal(t, 1, highPriorityKiller.calls)
}

func Test_initializeRuleBasedKillerInitializesQoSRuleAndRegisteredRules(t *testing.T) {
	t.Parallel()

	defaultKiller := &recordingManagerKiller{name: "default"}
	qosKiller := &recordingManagerKiller{name: "qos"}
	highPriorityKiller := &recordingManagerKiller{name: "high-priority"}
	conf := &config.Configuration{
		GenericConfiguration: &generic.GenericConfiguration{
			QoSConfiguration: generic.NewQoSConfiguration(),
		},
		AgentConfiguration: &agent.AgentConfiguration{
			GenericAgentConfiguration: &agent.GenericAgentConfiguration{
				GenericEvictionConfiguration: &evictionconfig.GenericEvictionConfiguration{
					PodKiller: consts.KillerNameDeletionKiller,
					QoSPodKillers: map[string]string{
						apiconsts.PodAnnotationQoSLevelSharedCores: consts.KillerNameContainerKiller,
					},
				},
			},
			StaticAgentConfiguration: &agent.StaticAgentConfiguration{
				EvictionConfiguration: &evictionconfig.EvictionConfiguration{},
			},
		},
	}
	initializers := map[string]podkiller.InitFunc{
		consts.KillerNameDeletionKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return defaultKiller, nil
		},
		consts.KillerNameContainerKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return qosKiller, nil
		},
		highPriorityKiller.Name(): func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return highPriorityKiller, nil
		},
	}

	killer, err := initializeRuleBasedKiller(initializers, map[string]podkiller.RuleInitFunc{
		podkiller.KillerRuleNameQoSAware: podkiller.NewQoSAwareRule,
		"high-priority-rule": func(_ *config.Configuration, factory podkiller.KillerFactory) (podkiller.KillerRule, error) {
			killer, err := factory(highPriorityKiller.Name())
			if err != nil {
				return nil, err
			}
			return highPriorityManagerRule{killer: killer}, nil
		},
	}, conf, fake.NewSimpleClientset(), &events.FakeRecorder{}, metrics.DummyMetrics{})
	assert.NoError(t, err)

	err = killer.Evict(context.Background(), &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{
			apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelSharedCores,
		},
	}}, 0, "reason", "plugin")
	assert.NoError(t, err)
	assert.Equal(t, 0, defaultKiller.calls)
	assert.Equal(t, 1, qosKiller.calls)
	assert.Equal(t, 0, highPriorityKiller.calls)
}

func Test_initializeRuleBasedKillerDoesNotHardCodeQoSRule(t *testing.T) {
	t.Parallel()

	defaultKiller := &recordingManagerKiller{name: "default"}
	conf := makeConf()

	killer, err := initializeRuleBasedKiller(map[string]podkiller.InitFunc{
		consts.KillerNameEvictionKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return defaultKiller, nil
		},
	}, map[string]podkiller.RuleInitFunc{}, conf, fake.NewSimpleClientset(), &events.FakeRecorder{}, metrics.DummyMetrics{})
	if !assert.NoError(t, err) {
		return
	}

	err = killer.Evict(context.Background(), &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{
			apiconsts.PodAnnotationQoSLevelKey: apiconsts.PodAnnotationQoSLevelSharedCores,
		},
	}}, 0, "reason", "plugin")
	assert.NoError(t, err)
	assert.Equal(t, 1, defaultKiller.calls)
}

func Test_initializeRuleBasedKillerReturnsRuleInitializerError(t *testing.T) {
	t.Parallel()

	conf := makeConf()
	_, err := initializeRuleBasedKiller(map[string]podkiller.InitFunc{
		consts.KillerNameEvictionKiller: func(*config.Configuration, kubernetes.Interface, events.EventRecorder, metrics.MetricEmitter) (podkiller.Killer, error) {
			return podkiller.DummyKiller{}, nil
		},
	}, map[string]podkiller.RuleInitFunc{
		podkiller.KillerRuleNameQoSAware: podkiller.NewQoSAwareRule,
		"failed-rule": func(*config.Configuration, podkiller.KillerFactory) (podkiller.KillerRule, error) {
			return nil, fmt.Errorf("init rule failed")
		},
	}, conf, fake.NewSimpleClientset(), &events.FakeRecorder{}, metrics.DummyMetrics{})
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "init rule failed")
	}
}

// mockEvictionRecordManager is a mock implementation of EvictionRecordManager for testing
type mockEvictionRecordManager struct {
	records map[string]record.EvictionRecord
	err     error
}

func (m *mockEvictionRecordManager) GetEvictionRecords(_ context.Context, _ []*v1.Pod) (map[string]record.EvictionRecord, error) {
	return m.records, m.err
}

func (m *mockEvictionRecordManager) Run(_ context.Context) {}

func TestEvictionManager_getEvictionRecords(t *testing.T) {
	t.Parallel()

	// Test case 1: Normal case with records
	t.Run("normal case with records", func(t *testing.T) {
		t.Parallel()

		// Prepare test data
		pods := map[string]*v1.Pod{
			"pod-1": {
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-1",
					UID:  "pod-1",
				},
			},
			"pod-2": {
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-2",
					UID:  "pod-2",
				},
			},
		}

		mockRecords := map[string]record.EvictionRecord{
			"pod-1": {
				HasPDB:             true,
				Buckets:            record.Buckets{List: []record.Bucket{{Time: 1, Count: 2, Duration: 3}}},
				DisruptionsAllowed: 1,
				CurrentHealthy:     2,
				DesiredHealthy:     3,
				ExpectedPods:       4,
			},
			"pod-2": {
				HasPDB:             false,
				Buckets:            record.Buckets{List: []record.Bucket{{Time: 4, Count: 5, Duration: 6}}},
				DisruptionsAllowed: 0,
				CurrentHealthy:     1,
				DesiredHealthy:     2,
				ExpectedPods:       3,
			},
		}

		// Create mock record manager
		mockRecordManager := &mockEvictionRecordManager{
			records: mockRecords,
			err:     nil,
		}

		// Create eviction manager with mock record manager
		mgr, err := NewEvictionManager(&client.GenericClientSet{}, nil, makeMetaServer(), metrics.DummyMetrics{}, makeConf())
		assert.NoError(t, err)
		mgr.recordManager = mockRecordManager

		// Call the function
		result := mgr.getEvictionRecords(context.Background(), pods)

		// Verify the result
		assert.NotNil(t, result)
		assert.Len(t, result, 2)

		// Check the content of the result
		assert.Contains(t, result, "pod-1")
		assert.Contains(t, result, "pod-2")

		// Verify the content of the first record
		evictionRecord1 := result["pod-1"]
		assert.Equal(t, "pod-1", evictionRecord1.Uid)
		assert.Equal(t, true, evictionRecord1.HasPdb)
		assert.Equal(t, int32(1), evictionRecord1.DisruptionsAllowed)
		assert.Equal(t, int32(2), evictionRecord1.CurrentHealthy)
		assert.Equal(t, int32(3), evictionRecord1.DesiredHealthy)
		assert.Equal(t, int32(4), evictionRecord1.ExpectedPods)
		assert.NotNil(t, evictionRecord1.Buckets)
		assert.Len(t, evictionRecord1.Buckets.List, 1)
		assert.Equal(t, int64(1), evictionRecord1.Buckets.List[0].Time)
		assert.Equal(t, int64(2), evictionRecord1.Buckets.List[0].Count)
		assert.Equal(t, int64(3), evictionRecord1.Buckets.List[0].Duration)

		// Verify the content of the second record
		evictionRecord2 := result["pod-2"]
		assert.Equal(t, "pod-2", evictionRecord2.Uid)
		assert.Equal(t, false, evictionRecord2.HasPdb)
		assert.Equal(t, int32(0), evictionRecord2.DisruptionsAllowed)
		assert.Equal(t, int32(1), evictionRecord2.CurrentHealthy)
		assert.Equal(t, int32(2), evictionRecord2.DesiredHealthy)
		assert.Equal(t, int32(3), evictionRecord2.ExpectedPods)
		assert.NotNil(t, evictionRecord2.Buckets)
		assert.Len(t, evictionRecord2.Buckets.List, 1)
		assert.Equal(t, int64(4), evictionRecord2.Buckets.List[0].Time)
		assert.Equal(t, int64(5), evictionRecord2.Buckets.List[0].Count)
		assert.Equal(t, int64(6), evictionRecord2.Buckets.List[0].Duration)
	})

	// Test case 2: Error case
	t.Run("error case", func(t *testing.T) {
		t.Parallel()

		// Prepare test data
		pods := map[string]*v1.Pod{
			"pod-1": {
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-1",
					UID:  "pod-1",
				},
			},
		}

		// Create mock record manager with error
		mockRecordManager := &mockEvictionRecordManager{
			records: nil,
			err:     fmt.Errorf("mock error"),
		}

		// Create eviction manager with mock record manager
		mgr, err := NewEvictionManager(&client.GenericClientSet{}, nil, makeMetaServer(), metrics.DummyMetrics{}, makeConf())
		assert.NoError(t, err)
		mgr.recordManager = mockRecordManager

		// Call the function
		result := mgr.getEvictionRecords(context.Background(), pods)

		// Verify the result
		assert.Nil(t, result)
	})

	// Test case 3: Empty records
	t.Run("empty records", func(t *testing.T) {
		t.Parallel()

		// Prepare test data
		pods := map[string]*v1.Pod{
			"pod-1": {
				ObjectMeta: metav1.ObjectMeta{
					Name: "pod-1",
					UID:  "pod-1",
				},
			},
		}

		// Create mock record manager with empty records
		mockRecordManager := &mockEvictionRecordManager{
			records: map[string]record.EvictionRecord{},
			err:     nil,
		}

		// Create eviction manager with mock record manager
		mgr, err := NewEvictionManager(&client.GenericClientSet{}, nil, makeMetaServer(), metrics.DummyMetrics{}, makeConf())
		assert.NoError(t, err)
		mgr.recordManager = mockRecordManager

		// Call the function
		result := mgr.getEvictionRecords(context.Background(), pods)

		// Verify the result
		assert.NotNil(t, result)
		assert.Len(t, result, 0)
	})
}

type mockNodeFetcher struct{}

func (m *mockNodeFetcher) Run(ctx context.Context) {}

func (m *mockNodeFetcher) GetNode(ctx context.Context) (*v1.Node, error) {
	return &v1.Node{}, nil
}

func TestEvictionManager_Run(t *testing.T) {
	t.Parallel()

	mgr := makeEvictionManager(t)
	mgr.metaGetter.NodeFetcher = &mockNodeFetcher{}
	mgr.metaGetter.CNRFetcher = &cnr.CNRFetcherStub{
		CNR: &v1alpha1.CustomNodeResource{},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go mgr.Run(ctx)

	time.Sleep(1 * time.Second)
	cancel()

	res := general.GetRegisterReadinessCheckResult()

	assert.Contains(t, res, general.HealthzCheckName(reportCNRTaintHealthCheckName))
	assert.Contains(t, res, general.HealthzCheckName(reportTaintHealthCheckName))
	assert.Contains(t, res, general.HealthzCheckName(evictionManagerHealthCheckName))
}

func TestMetricsPodToEvictAddsPodMetricAnnotations(t *testing.T) {
	t.Parallel()

	emitter := &recordingMetricEmitter{}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels: map[string]string{
				"app": "test",
			},
			Annotations: map[string]string{
				apiconsts.PodAnnotationSaleModeKey: apiconsts.PodSaleModeSpot,
			},
		},
	}

	metricsPodToEvict(emitter, nil, "plugin-a", pod, false,
		sets.NewString("app"),
		sets.NewString(apiconsts.PodAnnotationSaleModeKey, "missing.annotation"))

	assert.Equal(t, MetricsNameVictimPodCNT, emitter.key)
	assert.Equal(t, int64(1), emitter.val)
	assert.Equal(t, metrics.MetricTypeNameRaw, emitter.emitType)

	tagMap := metricTagsToMap(emitter.tags)
	assert.Equal(t, "plugin-a", tagMap["name"])
	assert.Equal(t, "test", tagMap["pod_app"])
	assert.Equal(t, apiconsts.PodSaleModeSpot, tagMap["pod_anno_"+apiconsts.PodAnnotationSaleModeKey])
	assert.Equal(t, UserUnknown, tagMap["pod_anno_missing.annotation"])
}

// This fixture verifies the manager contract that NUMA plans rely on: selection
// consumes a successful threshold from this round, never the previous one.
type roundContractEndpoint struct {
	pluginSkeleton
	calls        []string
	met          bool
	thresholdErr error
	victim       *v1.Pod
}

func (p *roundContractEndpoint) GetEvictPods(context.Context, *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	p.calls = append(p.calls, "get")
	return &pluginapi.GetEvictPodsResponse{}, nil
}

func (p *roundContractEndpoint) ThresholdMet(context.Context, *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	p.calls = append(p.calls, "threshold")
	if p.thresholdErr != nil {
		return nil, p.thresholdErr
	}
	met := pluginapi.ThresholdMetType_NOT_MET
	if p.met {
		met = pluginapi.ThresholdMetType_HARD_MET
	}
	return &pluginapi.ThresholdMetResponse{MetType: met}, nil
}

func (p *roundContractEndpoint) GetTopEvictionPods(context.Context, *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	p.calls = append(p.calls, "top")
	return &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{p.victim}}, nil
}

func TestEvictionManagerUsesCurrentRoundThreshold(t *testing.T) {
	t.Parallel()
	for _, dryRun := range []bool{false, true} {
		dryRun := dryRun
		t.Run(fmt.Sprintf("dryRun=%t", dryRun), func(t *testing.T) {
			t.Parallel()
			mgr := makeEvictionManager(t)
			ep := &roundContractEndpoint{met: true, victim: pods[0]}
			mgr.endpoints = map[string]endpointpkg.Endpoint{"round-contract": ep}
			if dryRun {
				mgr.conf.GetDynamicConfiguration().DryRun = []string{"round-contract"}
			}
			collector, err := mgr.collectEvictionResult(context.Background(), pods)
			assert.NoError(t, err)
			assert.Equal(t, []string{"get", "threshold", "top"}, ep.calls)
			assert.Equal(t, !dryRun, len(collector.getForceEvictPods()) > 0)
			for _, failed := range []bool{false, true} {
				ep.calls = nil
				ep.met = false
				if failed {
					ep.thresholdErr = fmt.Errorf("threshold unavailable")
				}
				collector, err = mgr.collectEvictionResult(context.Background(), pods)
				if failed {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, []string{"get", "threshold"}, ep.calls)
				assert.Empty(t, collector.getForceEvictPods())
				assert.Empty(t, mgr.thresholdsFirstObservedAt, "old threshold must not survive recovery or failure")
			}
		})
	}
}

type lifecycleTrackingEndpoint struct {
	roundContractEndpoint
	startedCh chan struct{}
	stops     int32
}

func (p *lifecycleTrackingEndpoint) Start() {
	close(p.startedCh)
}

func (p *lifecycleTrackingEndpoint) Stop() {
	atomic.AddInt32(&p.stops, 1)
}

func TestEvictionManagerStopsEndpointsOnExit(t *testing.T) {
	t.Parallel()

	mgr := makeEvictionManager(t)
	mgr.metaGetter.NodeFetcher = &mockNodeFetcher{}
	mgr.metaGetter.CNRFetcher = &cnr.CNRFetcherStub{
		CNR: &v1alpha1.CustomNodeResource{},
	}
	ep := &lifecycleTrackingEndpoint{startedCh: make(chan struct{})}
	mgr.endpoints = map[string]endpointpkg.Endpoint{"lifecycle-tracking": ep}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx)
	}()

	select {
	case <-ep.startedCh:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("endpoint did not start")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("eviction manager did not exit after cancel")
	}

	assert.Equal(t, int32(1), atomic.LoadInt32(&ep.stops))
}
