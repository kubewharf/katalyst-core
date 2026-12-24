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
	"fmt"
	"math"
	"reflect"
	"time"

	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

const (
	MemoryPressureSnapshotKey           = "kubelet.memory.pressure.snapshot"
	metricsNameKubeletMemorySampleError = "kubelet_memory_sample_error_count"
)

// MemoryPressureSnapshot contains only Summary data. Consumers bound its age by
// SampleTime and interpret kubelet configuration independently of collection.
// NodeCapacityBytes is optional: only custom system budgets require it.
type MemoryPressureSnapshot struct {
	NodeStartTime      time.Time
	KubeletStartTime   time.Time
	PodCgroupStartTime time.Time
	SampleTime         time.Time
	AvailableBytes     int64
	CapacityBytes      int64
	NodeCapacityBytes  int64
}

func (p *KubeletSummaryProvisioner) processMemoryPressureSnapshot(summary *statsapi.Summary) {
	snapshot, err := newMemoryPressureSnapshot(summary, p.nodeName)
	if err != nil {
		general.Warningf("invalid kubelet Pod-domain memory: %v", err)
		_ = p.emitter.StoreInt64(metricsNameKubeletMemorySampleError, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: metricsTagKeyErrorClass, Val: collectionErrorClassInvalid})
		return
	}
	previous, _ := p.metricStore.GetByStringIndex(MemoryPressureSnapshotKey).(*MemoryPressureSnapshot)
	// Repeated upstream samples must not acquire a new timestamp. Identity or
	// raw capacity changes at the same timestamp still need to be published.
	if !reflect.DeepEqual(previous, snapshot) {
		p.metricStore.SetByStringIndex(MemoryPressureSnapshotKey, snapshot)
	}
}

func newMemoryPressureSnapshot(summary *statsapi.Summary, expectedNode string) (*MemoryPressureSnapshot, error) {
	if summary == nil || summary.Node.NodeName == "" || (expectedNode != "" && summary.Node.NodeName != expectedNode) || summary.Node.StartTime.IsZero() {
		return nil, fmt.Errorf("invalid kubelet node identity")
	}
	s := &MemoryPressureSnapshot{NodeStartTime: summary.Node.StartTime.Time}
	// Missing or invalid node capacity does not invalidate an otherwise usable
	// Pod-domain sample. Custom reserve validation is owned by the consumer.
	if m := summary.Node.Memory; m != nil && m.AvailableBytes != nil && m.WorkingSetBytes != nil {
		a, w := *m.AvailableBytes, *m.WorkingSetBytes
		if a <= math.MaxInt64 && w <= math.MaxInt64-a {
			s.NodeCapacityBytes = int64(a + w)
		}
	}
	count := 0
	for _, c := range summary.Node.SystemContainers {
		if c.Name == statsapi.SystemContainerKubelet {
			s.KubeletStartTime = c.StartTime.Time
		}
		if c.Name != statsapi.SystemContainerPods {
			continue
		}
		count++
		s.PodCgroupStartTime = c.StartTime.Time
		m := c.Memory
		if m == nil || m.AvailableBytes == nil || m.WorkingSetBytes == nil || m.Time.IsZero() {
			return nil, fmt.Errorf("missing Pod-domain memory")
		}
		a, w := *m.AvailableBytes, *m.WorkingSetBytes
		if a > math.MaxInt64 || w > math.MaxInt64-a || a+w == 0 {
			return nil, fmt.Errorf("invalid Pod-domain capacity")
		}
		s.AvailableBytes, s.CapacityBytes, s.SampleTime = int64(a), int64(a+w), m.Time.Time
	}
	if count != 1 {
		return nil, fmt.Errorf("missing or duplicate pods system container")
	}
	return s, nil
}
