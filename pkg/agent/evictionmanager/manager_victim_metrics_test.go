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
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/rule"
	pkgconfig "github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func TestVictimMetricsNativeQoS(t *testing.T) {
	t.Parallel()
	guaranteed := v1.Container{Name: "main", Resources: v1.ResourceRequirements{
		Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
		Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("1"), v1.ResourceMemory: resource.MustParse("1Gi")},
	}}
	burstable := v1.Container{Name: "main", Resources: v1.ResourceRequirements{
		Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("1Gi")},
	}}
	for _, test := range []struct {
		name   string
		spec   v1.PodSpec
		status v1.PodQOSClass
		want   v1.PodQOSClass
	}{
		{"BestEffort ignores stale status", v1.PodSpec{Containers: []v1.Container{{Name: "main"}}}, v1.PodQOSGuaranteed, v1.PodQOSBestEffort},
		{"Burstable without status", v1.PodSpec{Containers: []v1.Container{burstable}}, "", v1.PodQOSBurstable},
		{"Guaranteed without status", v1.PodSpec{Containers: []v1.Container{guaranteed}}, "", v1.PodQOSGuaranteed},
		{"init container affects QoS", v1.PodSpec{Containers: []v1.Container{guaranteed}, InitContainers: []v1.Container{burstable}}, "", v1.PodQOSBurstable},
		{"all containers affect QoS", v1.PodSpec{Containers: []v1.Container{guaranteed, {Name: "sidecar"}}}, "", v1.PodQOSBurstable},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, path := range []string{"victim", "dryRun evict", "dryRun force evict", "dryRun top soft", "dryRun top force"} {
				path := path
				t.Run(path, func(t *testing.T) {
					t.Parallel()
					pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "workload", UID: "workload"}, Spec: *test.spec.DeepCopy(), Status: v1.PodStatus{QOSClass: test.status}}
					before := pod.DeepCopy()
					conf := pkgconfig.NewConfiguration()
					emitter := &recordingMetricEmitter{}
					collector := newEvictionRespCollector(nil, conf, emitter)
					switch path {
					case "victim":
						metricPodsToEvict(emitter, rule.RuledEvictPodList{{EvictPod: &pluginapi.EvictPod{Pod: pod, EvictionPluginName: "test-memory"}}}, conf.QoSConfiguration, nil, nil)
					case "dryRun evict", "dryRun force evict":
						collector.collectEvictPods([]string{"*"}, "test-memory", &pluginapi.GetEvictPodsResponse{EvictPods: []*pluginapi.EvictPod{{Pod: pod, ForceEvict: path == "dryRun force evict"}}})
					case "dryRun top soft":
						collector.collectTopSoftEvictionPods([]string{"*"}, "test-memory", &pluginapi.ThresholdMetResponse{}, &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{pod}})
					case "dryRun top force":
						collector.collectTopEvictionPods([]string{"*"}, "test-memory", &pluginapi.ThresholdMetResponse{}, &pluginapi.GetTopEvictionPodsResponse{TargetPods: []*v1.Pod{pod}})
					}
					key := MetricsNameDryRunVictimPodCNT
					if path == "victim" {
						key = MetricsNameVictimPodCNT
					}
					require.Equal(t, key, emitter.key)
					require.Equal(t, int64(1), emitter.val)
					require.Equal(t, metrics.MetricTypeNameRaw, emitter.emitType)
					require.Equal(t, map[string]string{
						"name": "test-memory", "type": "plugin", "victim_ns": "default", "victim_name": "workload", "qos": "shared_cores", "native_qos": string(test.want), "priority": genPodPriorityMetricValue(pod),
					}, metricTagsToMap(emitter.tags))
					require.Empty(t, collector.getForceEvictPods())
					require.Empty(t, collector.getSoftEvictPods())
					require.Equal(t, before, pod, "metrics must not mutate the pod")
				})
			}
		})
	}
}
