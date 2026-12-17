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
	"fmt"
	"strconv"
	"time"

	v1 "k8s.io/api/core/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/qos"
)

const (
	numaDomainPodListTimeout = time.Second
	numaDomainRatioMetric    = "numa_domain_available_to_low_ratio"
	numaDomainResultMetric   = "numa_domain_gate_decision_count"

	// Available memory is free pages plus discounted reclaimable pages.
	numaDomainReasonInsufficientAvailableMemory = "insufficient_available_memory"
	numaDomainReasonSufficientAvailableMemory   = "sufficient_available_memory"
	numaDomainReasonPodInventoryUnavailable     = "pod_inventory_unavailable"
	numaDomainReasonBindingUnresolved           = "binding_unresolved"
	numaDomainReasonSampleUnavailable           = "domain_sample_unavailable"
)

// buildNumaDomains intersects only the Pod sets that contain each NUMA. An
// exclusive Pod spanning several NUMAs cannot widen a narrower binding that
// overlaps one of them.
func buildNumaDomains(nodes machine.CPUSet, pods []*v1.Pod, qosConf *generic.QoSConfiguration) (map[int]machine.CPUSet, error) {
	domains := make(map[int]machine.CPUSet, nodes.Size())
	bound := machine.NewCPUSet()
	hasUnbound := false
	for _, pod := range pods {
		if !native.PodIsActive(pod) {
			continue
		}
		level, err := qosConf.GetQoSLevelForPod(pod)
		if err != nil {
			return nil, fmt.Errorf("classify Pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		if level != apiconsts.PodAnnotationQoSLevelSharedCores && level != apiconsts.PodAnnotationQoSLevelDedicatedCores {
			continue
		}
		placement, err := qos.GetActualNUMABindingResultSet(qosConf, pod)
		if err != nil {
			return nil, fmt.Errorf("read NUMA binding for Pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		if placement.IsEmpty() {
			hasUnbound = true
			continue
		}
		if !placement.IsSubsetOf(nodes) {
			return nil, fmt.Errorf("NUMA binding for Pod %s/%s is outside node topology: %s", pod.Namespace, pod.Name, placement.String())
		}
		for _, numaID := range placement.ToSliceNoSortInt() {
			bound.Add(numaID)
			if domain, ok := domains[numaID]; ok {
				domains[numaID] = domain.Intersection(placement)
			} else {
				domains[numaID] = placement
			}
		}
	}
	// The inferred pool and explicitly bound NUMAs are disjoint by construction.
	unbound := nodes.Difference(bound)
	for _, numaID := range unbound.ToSliceNoSortInt() {
		if hasUnbound {
			domains[numaID] = unbound
		} else {
			domains[numaID] = machine.NewCPUSet(numaID)
		}
	}
	return domains, nil
}

func numaDomainPages(domain machine.CPUSet, samples map[int]numaZoneSample) (free, reclaimable uint64, ok bool) {
	if domain.IsEmpty() {
		return 0, 0, false
	}
	for _, numaID := range domain.ToSliceNoSortInt() {
		sample, present := samples[numaID]
		if !present || !sample.LowValid {
			return 0, 0, false
		}
		free += sample.Free
		reclaimable += sample.FileInactive + sample.SlabReclaimable
	}
	return free, reclaimable, true
}

func (n *NumaMemoryPressurePlugin) applyNumaDomainGate(ctx context.Context, nodes machine.CPUSet, samples map[int]numaZoneSample, factor float64) {
	var candidates []int
	for numaID, decision := range n.state.plan.decisions {
		snapshot := decision.watermark
		if decision.action != actionNoop && snapshot.free >= snapshot.min {
			candidates = append(candidates, numaID)
		}
	}
	if len(candidates) == 0 {
		return
	}

	podCtx, cancel := context.WithTimeout(ctx, numaDomainPodListTimeout)
	defer cancel()
	// Protected Pods constrain the domain too. Reuse the Pod fetcher's cache,
	// maintained by cgroup events and periodic synchronization.
	pods, err := n.metaServer.GetPodList(podCtx, native.PodIsActive)
	var domains map[int]machine.CPUSet
	var unavailableReason string
	if err != nil {
		unavailableReason = numaDomainReasonPodInventoryUnavailable
	} else if domains, err = buildNumaDomains(nodes, pods, n.qosConf); err != nil {
		unavailableReason = numaDomainReasonBindingUnresolved
	}
	if err != nil {
		general.Warningf("cannot evaluate NUMA domain available memory: %v", err)
	}
	for _, numaID := range candidates {
		decision := n.state.plan.decisions[numaID]
		reason := unavailableReason
		domain := domains[numaID]
		if reason == "" {
			free, reclaimable, ok := numaDomainPages(domain, samples)
			if !ok {
				reason = numaDomainReasonSampleUnavailable
			} else {
				available := float64(free) + factor*float64(reclaimable)
				// Use the pressured NUMA's effective low for the entire domain.
				low := float64(domain.Size()) * float64(decision.watermark.low)
				reason = numaDomainReasonSufficientAvailableMemory
				if available < low {
					reason = numaDomainReasonInsufficientAvailableMemory
				}
				_ = n.emitter.StoreFloat64(numaDomainRatioMetric, available/low, metrics.MetricTypeNameRaw,
					metrics.MetricTag{Key: metricsTagKeyNumaID, Val: strconv.Itoa(numaID)})
				general.Infof("NUMA %d domain %s: free=%d reclaimable=%d factor=%g available=%g low=%g reason=%s",
					numaID, domain.String(), free, reclaimable, factor, available, low, reason)
			}
		}
		if reason != numaDomainReasonInsufficientAvailableMemory {
			// Finalize this detection before publication. Suppressing an action
			// does not erase sustained local pressure counts or create a new round.
			delete(n.state.plan.decisions, numaID)
		}
		_ = n.emitter.StoreInt64(numaDomainResultMetric, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: metricsTagKeyNumaID, Val: strconv.Itoa(numaID)},
			metrics.MetricTag{Key: metricsTagKeyGateReason, Val: reason})
	}
}
