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

package resource

import (
	"context"
	"math/bits"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/reporter/manager"
	hmadvisor "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/sysadvisor/qosaware/reporter"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

type memoryHeadroomManagerImpl struct {
	*GenericHeadroomManager
	initialized bool // a complete window has been successfully published
}

func NewMemoryHeadroomManager(emitter metrics.MetricEmitter, metaServer *metaserver.MetaServer, metaCache metacache.MetaCache,
	conf *config.Configuration, headroomAdvisor hmadvisor.ResourceAdvisor,
) (manager.HeadroomManager, error) {
	gm := NewGenericHeadroomManager(
		v1.ResourceMemory,
		false,
		false,
		conf.HeadroomReporterSyncPeriod,
		headroomAdvisor,
		emitter,
		generateMemoryWindowOptions(conf.HeadroomReporterConfiguration),
		generateReclaimedMemoryOptionsFunc(conf.DynamicAgentConfiguration),
		metaServer,
		metaCache,
		WithSlidingWindowFactory(newMemoryWindow),
	)
	return &memoryHeadroomManagerImpl{GenericHeadroomManager: gm}, nil
}

// Memory applies step limits to the published values, not the window's samples.
func newMemoryWindow(opts general.SmoothWindowOpts) general.SmoothWindow {
	if opts.WindowSize < 1 {
		opts.WindowSize = 1
	}
	return general.NewAggregatorSmoothWindow(opts)
}

func (m *memoryHeadroomManagerImpl) Run(ctx context.Context) {
	wait.UntilWithContext(ctx, m.sync, m.syncPeriod)
}

func (m *memoryHeadroomManagerImpl) sync(_ context.Context) {
	m.Lock()
	defer m.Unlock()

	opts := m.getReclaimOptions()
	if !opts.EnableReclaim {
		m.disableHeadroom()
		return
	}
	originTotal, numa, err := m.advisorHeadroom()
	if err != nil {
		general.ErrorS(err, "get advisor headroom", "resource", m.resourceName)
		return
	}
	reportTotal, allocations, ok := m.windowHeadroom(originTotal, numa, opts)
	if !ok {
		return
	}
	general.Infof("headroom manager for %s with originResultFromAdvisor: %s, reportResult: %s, reservedResourceForReport: %s",
		m.resourceName, originTotal.String(), reportTotal.String(), opts.ReservedResourceForReport.String())
	if m.publishHeadroom(reportTotal, allocations, nil) {
		m.initialized = true
	}
}

func (m *memoryHeadroomManagerImpl) disableHeadroom() {
	if !m.reportSlidingWindow.Empty() || len(m.reportNUMASlidingWindow) != 0 {
		m.reportSlidingWindow = m.newSlidingWindow()
		m.reportNUMASlidingWindow = make(map[int]general.SmoothWindow)
	}
	allocations := make(map[int]resource.Quantity)
	for _, id := range m.metaServer.CPUDetails.NUMANodes().ToSliceInt() {
		allocations[id] = resource.Quantity{}
	}
	m.publishHeadroom(resource.Quantity{}, allocations, nil)
}

// windowHeadroom waits for a complete window before the first publication.
// Afterwards the current sample can lower the result without waiting for the window.
func (m *memoryHeadroomManagerImpl) windowHeadroom(total resource.Quantity, numa map[int]resource.Quantity, opts GenericReclaimOptions) (resource.Quantity, map[int]resource.Quantity, bool) {
	if total.Sign() < 0 {
		general.Warningf("skip update reclaimed resource %s with negative advisor total headroom: %s", m.resourceName, total.String())
		return resource.Quantity{}, nil, false
	}
	for id, value := range numa {
		if value.Sign() < 0 {
			general.Warningf("skip update reclaimed resource %s with negative advisor numa %d headroom: %s", m.resourceName, id, value.String())
			return resource.Quantity{}, nil, false
		}
	}

	nodes := m.metaServer.CPUDetails.NUMANodes().ToSliceInt()
	current := make(map[int]int64, len(nodes))
	smoothed := make(map[int]int64, len(nodes))
	windowTotal := m.reportSlidingWindow.GetWindowedResources(total)
	ready := windowTotal != nil
	// A successful canonical policy only lists eligible NUMAs. Missing physical
	// NUMAs are zero, not stale allocations or missing samples.
	for _, id := range nodes {
		value := numa[id]
		current[id] = value.Value()
		if q := m.numaSlidingWindow(id).GetWindowedResources(value); q != nil {
			smoothed[id] = q.Value()
		} else {
			ready = false
		}
	}
	if !ready && !m.initialized {
		general.Infof("skip update reclaimed resource %s without enough valid sample", m.resourceName)
		return resource.Quantity{}, nil, false
	}
	scaleMemoryWindow(current, memoryReportBudget(total, opts))
	if ready {
		scaleMemoryWindow(smoothed, memoryReportBudget(*windowTotal, opts))
	}
	if m.initialized {
		m.limitRecovery(current, smoothed, ready)
	} else {
		for id, value := range current {
			current[id] = general.MinInt64(value, smoothed[id])
		}
	}

	allocations := make(map[int]resource.Quantity, len(current))
	for id, value := range current {
		allocations[id] = *resource.NewQuantity(value, resource.BinarySI)
	}
	return *resource.NewQuantity(sumMemoryWindow(current), resource.BinarySI), allocations, true
}

func memoryReportBudget(total resource.Quantity, opts GenericReclaimOptions) int64 {
	budget := total.DeepCopy()
	budget.Sub(opts.ReservedResourceForReport)
	if budget.Cmp(opts.MinReclaimedResourceForReport) < 0 {
		budget = opts.MinReclaimedResourceForReport
	}
	// The reporting minimum cannot create headroom above the sampled capacity.
	return general.MinInt64(total.Value(), general.MaxInt64(budget.Value(), 0))
}

func (m *memoryHeadroomManagerImpl) limitRecovery(current, smoothed map[int]int64, ready bool) {
	minStep := general.MaxInt64(m.slidingWindowOptions.MinStep.Value(), 0)
	maxStep := general.MaxInt64(m.slidingWindowOptions.MaxStep.Value(), 0)
	increases := make(map[int]int64)
	for id, ceiling := range current {
		previous := m.lastNUMAReportResult[id]
		last := previous.Value()
		if ceiling <= last {
			continue
		}
		current[id] = last
		if ready {
			step := general.MinInt64(ceiling, smoothed[id]) - last
			if step > 0 && step >= minStep {
				increases[id] = general.MinInt64(step, maxStep)
			}
		}
	}
	if len(increases) == 0 {
		return
	}
	// Lower values are applied first. Remaining increases share one node-wide step budget.
	decrease := m.lastReportResult.Value() - sumMemoryWindow(current)
	net := sumMemoryWindow(increases) - decrease
	if net > 0 && net < minStep {
		return
	}
	if net > maxStep {
		scaleMemoryWindow(increases, maxStep+decrease)
	}
	for id, step := range increases {
		current[id] += step
	}
}

func sumMemoryWindow(values map[int]int64) int64 {
	var total int64
	for _, value := range values {
		total += value
	}
	return total
}

// Scale down in bytes without rounding any NUMA up or redistributing its remainder.
func scaleMemoryWindow(values map[int]int64, budget int64) {
	total := sumMemoryWindow(values)
	if total <= budget {
		return
	}
	for id, value := range values {
		hi, lo := bits.Mul64(uint64(value), uint64(budget))
		share, _ := bits.Div64(hi, lo, uint64(total))
		values[id] = int64(share)
	}
}

func generateMemoryWindowOptions(conf *reporter.HeadroomReporterConfiguration) GenericSlidingWindowOptions {
	return GenericSlidingWindowOptions{
		SlidingWindowTime: conf.HeadroomReporterSlidingWindowTime,
		MinStep:           conf.HeadroomReporterSlidingWindowMinStep[v1.ResourceMemory],
		MaxStep:           conf.HeadroomReporterSlidingWindowMaxStep[v1.ResourceMemory],
		AggregateFunc:     conf.HeadroomReporterSlidingWindowAggregateFunction,
		AggregateArgs:     conf.HeadroomReporterSlidingWindowAggregateArguments,
	}
}

func generateReclaimedMemoryOptionsFunc(conf *dynamic.DynamicAgentConfiguration) GetGenericReclaimOptionsFunc {
	return func() GenericReclaimOptions {
		current := conf.GetDynamicConfiguration()
		return GenericReclaimOptions{
			EnableReclaim:                 current.EnableReclaim,
			ReservedResourceForReport:     current.ReservedResourceForReport[v1.ResourceMemory],
			MinReclaimedResourceForReport: current.MinReclaimedResourceForReport[v1.ResourceMemory],
		}
	}
}
