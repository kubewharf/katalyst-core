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
	"fmt"
	"math/bits"
	"sync"
	"time"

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
	initialized bool          // a complete window has been successfully published
	probePeriod time.Duration // decrease-only probe period; disabled unless shorter than syncPeriod
	valley      *memorySample // lowest raw advisor samples seen by probes since the last sync
}

type memorySample struct {
	total int64
	numa  map[int]int64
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
	return &memoryHeadroomManagerImpl{
		GenericHeadroomManager: gm,
		probePeriod:            conf.QoSAwarePluginConfiguration.SyncPeriod,
	}, nil
}

// Memory applies step limits to the published values, not the window's samples.
func newMemoryWindow(opts general.SmoothWindowOpts) general.SmoothWindow {
	if opts.WindowSize < 1 {
		opts.WindowSize = 1
	}
	return general.NewAggregatorSmoothWindow(opts)
}

func (m *memoryHeadroomManagerImpl) Run(ctx context.Context) {
	if m.probePeriod <= 0 || m.probePeriod >= m.syncPeriod {
		wait.UntilWithContext(ctx, m.sync, m.syncPeriod)
		return
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		wait.UntilWithContext(ctx, m.fastDrop, m.probePeriod)
	}()
	wait.UntilWithContext(ctx, m.sync, m.syncPeriod)
	wg.Wait()
}

// fastDrop publishes decreases between window syncs. Increases still wait for sync.
func (m *memoryHeadroomManagerImpl) fastDrop(_ context.Context) {
	m.Lock()
	defer m.Unlock()

	if !m.initialized {
		return
	}
	opts := m.getReclaimOptions()
	if !opts.EnableReclaim {
		return // sync owns disabling
	}
	total, numa, err := m.advisorHeadroom()
	if err == nil {
		err = validateMemorySample(total, numa)
	}
	if err != nil {
		general.InfofV(4, "skip fast drop for %s: %v", m.resourceName, err)
		return
	}

	nodes := m.metaServer.CPUDetails.NUMANodes().ToSliceInt()
	current := make(map[int]int64, len(nodes))
	for _, id := range nodes {
		value := numa[id]
		current[id] = value.Value()
	}
	m.recordValley(total.Value(), current)
	scaleMemoryWindow(current, memoryReportBudget(total, opts))

	maxStep := general.MaxInt64(m.slidingWindowOptions.MaxStep.Value(), 0)
	dropped, reset := false, false
	for id, value := range current {
		previous := m.lastNUMAReportResult[id]
		last := previous.Value()
		if value >= last {
			current[id] = last
			continue
		}
		dropped = true
		if maxStep > 0 && last-value >= maxStep {
			m.reportNUMASlidingWindow[id] = m.newSlidingWindow()
			reset = true
		}
	}
	if !dropped {
		return
	}
	if reset {
		// Old high samples must not drive recovery after a large drop.
		m.reportSlidingWindow = m.newSlidingWindow()
	}
	reportTotal := *resource.NewQuantity(sumMemoryWindow(current), resource.BinarySI)
	allocations := make(map[int]resource.Quantity, len(current))
	for id, value := range current {
		allocations[id] = *resource.NewQuantity(value, resource.BinarySI)
	}
	general.Infof("fast drop memory headroom to %s, reset window: %v", reportTotal.String(), reset)
	m.publishHeadroom(reportTotal, allocations, nil)
}

func (m *memoryHeadroomManagerImpl) recordValley(total int64, numa map[int]int64) {
	if m.valley == nil {
		m.valley = &memorySample{total: total, numa: make(map[int]int64, len(numa))}
		for id, value := range numa {
			m.valley.numa[id] = value
		}
		return
	}
	m.valley.total = general.MinInt64(m.valley.total, total)
	for id, value := range numa {
		if low, ok := m.valley.numa[id]; !ok || value < low {
			m.valley.numa[id] = value
		}
	}
}

func validateMemorySample(total resource.Quantity, numa map[int]resource.Quantity) error {
	if total.Sign() < 0 {
		return fmt.Errorf("negative advisor total headroom: %s", total.String())
	}
	for id, value := range numa {
		if value.Sign() < 0 {
			return fmt.Errorf("negative advisor numa %d headroom: %s", id, value.String())
		}
	}
	return nil
}

func lowerQuantity(value resource.Quantity, low int64, ok bool) resource.Quantity {
	if ok && low < value.Value() {
		return *resource.NewQuantity(low, resource.BinarySI)
	}
	return value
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
	m.valley = nil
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
	if err := validateMemorySample(total, numa); err != nil {
		general.Warningf("skip update reclaimed resource %s: %v", m.resourceName, err)
		return resource.Quantity{}, nil, false
	}

	nodes := m.metaServer.CPUDetails.NUMANodes().ToSliceInt()
	current := make(map[int]int64, len(nodes))
	smoothed := make(map[int]int64, len(nodes))
	var valleyTotal int64
	hasValley := m.valley != nil
	if hasValley {
		valleyTotal = m.valley.total
	}
	windowTotal := m.reportSlidingWindow.GetWindowedResources(lowerQuantity(total, valleyTotal, hasValley))
	ready := windowTotal != nil
	// A successful canonical policy only lists eligible NUMAs. Missing physical
	// NUMAs are zero, not stale allocations or missing samples.
	for _, id := range nodes {
		value := numa[id]
		current[id] = value.Value()
		var low int64
		var ok bool
		if hasValley {
			low, ok = m.valley.numa[id]
		}
		if q := m.numaSlidingWindow(id).GetWindowedResources(lowerQuantity(value, low, ok)); q != nil {
			smoothed[id] = q.Value()
		} else {
			ready = false
		}
	}
	m.valley = nil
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
		// Floor division during scaling can drop the net increase below minStep.
		net = sumMemoryWindow(increases) - decrease
		if net > 0 && net < minStep {
			return
		}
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
