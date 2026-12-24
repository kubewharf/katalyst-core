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
	"errors"
	"io/ioutil"
	"sync"
	"testing"
	"time"

	info "github.com/google/cadvisor/info/v1"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/options"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	hmadvisor "github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func generateTestMetaServer(t *testing.T) *metaserver.MetaServer {
	cpuTopology, err := machine.GenerateDummyCPUTopology(96, 2, 2)
	require.NoError(t, err)
	return &metaserver.MetaServer{
		MetaAgent: &agent.MetaAgent{
			KatalystMachineInfo: &machine.KatalystMachineInfo{
				MachineInfo: &info.MachineInfo{
					NumCores:       96,
					MemoryCapacity: 500 << 30,
				},
				CPUTopology: cpuTopology,
			},
		},
		ServiceProfilingManager: &spd.DummyServiceProfilingManager{},
	}
}

func generateMachineConfig(t *testing.T) *config.Configuration {
	testConfiguration, err := options.NewOptions().Config()
	require.NoError(t, err)
	require.NotNil(t, testConfiguration)

	tmpStateDir, err := ioutil.TempDir("", "sys-advisor-test")
	require.NoError(t, err)
	testConfiguration.GenericSysAdvisorConfiguration.StateFileDirectory = tmpStateDir

	return testConfiguration
}

func newTestMetaCache(t *testing.T) *metacache.MetaCacheImp {
	metaCache, err := metacache.NewMetaCacheImp(generateMachineConfig(t), metricspool.DummyMetricsEmitterPool{}, metric.NewFakeMetricsFetcher(metrics.DummyMetrics{}))
	require.NoError(t, err)
	require.NotNil(t, metaCache)
	return metaCache
}

func TestNewGenericHeadroomManager(t *testing.T) {
	t.Parallel()

	type args struct {
		name                  v1.ResourceName
		useMilliValue         bool
		reportMillValue       bool
		syncPeriod            time.Duration
		headroomAdvisor       hmadvisor.ResourceAdvisor
		emitter               metrics.MetricEmitter
		slidingWindowOptions  GenericSlidingWindowOptions
		getReclaimOptionsFunc GetGenericReclaimOptionsFunc
		metaServer            *metaserver.MetaServer
	}

	tests := []struct {
		name string
		args args
	}{
		{
			name: "test for cpu",
			args: args{
				name:            v1.ResourceCPU,
				useMilliValue:   true,
				syncPeriod:      30 * time.Second,
				headroomAdvisor: hmadvisor.NewResourceAdvisorStub(),
				emitter:         metrics.DummyMetrics{},
				slidingWindowOptions: GenericSlidingWindowOptions{
					SlidingWindowTime: 2 * time.Minute,
					MinStep:           resource.MustParse("0.3"),
					MaxStep:           resource.MustParse("4"),
				},
				getReclaimOptionsFunc: func() GenericReclaimOptions {
					return GenericReclaimOptions{
						EnableReclaim:                 true,
						ReservedResourceForReport:     resource.MustParse("10"),
						MinReclaimedResourceForReport: resource.MustParse("4"),
					}
				},
				metaServer: generateTestMetaServer(t),
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mgr := NewGenericHeadroomManager(tt.args.name, tt.args.useMilliValue, tt.args.reportMillValue,
				tt.args.syncPeriod, tt.args.headroomAdvisor, tt.args.emitter,
				tt.args.slidingWindowOptions, tt.args.getReclaimOptionsFunc,
				tt.args.metaServer, newTestMetaCache(t))
			mgr.newSlidingWindow()
		})
	}
}

func TestGenericHeadroomManager_Allocatable(t *testing.T) {
	t.Parallel()

	r := hmadvisor.NewResourceAdvisorStub()
	var optionsLock sync.Mutex
	reclaimOptions := GenericReclaimOptions{
		EnableReclaim:                 true,
		ReservedResourceForReport:     resource.MustParse("10"),
		MinReclaimedResourceForReport: resource.MustParse("4"),
	}
	m := NewGenericHeadroomManager(v1.ResourceCPU, true, false,
		30*time.Millisecond, r, metrics.DummyMetrics{},
		GenericSlidingWindowOptions{
			SlidingWindowTime: 180 * time.Millisecond,
			MinStep:           resource.MustParse("0.3"),
			MaxStep:           resource.MustParse("4"),
		},
		func() GenericReclaimOptions {
			optionsLock.Lock()
			defer optionsLock.Unlock()
			return reclaimOptions
		},
		generateTestMetaServer(t),
		newTestMetaCache(t),
	)

	var (
		err         error
		allocatable resource.Quantity
	)

	// first get allocatable with notFound error return
	_, err = m.GetAllocatable()
	require.Error(t, err)

	// One sample does not fill the six-sample window.
	r.SetHeadroom(v1.ResourceCPU, resource.MustParse("20"))
	m.sync(context.Background())
	_, err = m.GetAllocatable()
	require.Error(t, err)

	// Fill the remaining samples synchronously before reading the report.
	for i := 1; i < int(m.slidingWindowOptions.SlidingWindowTime/m.syncPeriod); i++ {
		m.sync(context.Background())
	}
	allocatable, err = m.GetAllocatable()
	require.NoError(t, err)
	require.Equal(t, int64(10000), allocatable.MilliValue())

	// update reclaim options to disable reclaim, return zero next getting allocatable
	optionsLock.Lock()
	reclaimOptions.EnableReclaim = false
	optionsLock.Unlock()
	m.sync(context.Background())
	allocatable, err = m.GetAllocatable()
	require.NoError(t, err)
	require.Equal(t, int64(0), allocatable.MilliValue())

	optionsLock.Lock()
	reclaimOptions.EnableReclaim = true
	reclaimOptions.MinReclaimedResourceForReport = resource.MustParse("100")
	optionsLock.Unlock()
	m.sync(context.Background())
	capacity, err := m.GetCapacity()
	require.NoError(t, err)
	require.Equal(t, int64(100000), capacity.MilliValue())
}

func TestGenericHeadroomManager_ApportionFailurePreservesState(t *testing.T) {
	t.Parallel()

	manager, metaCache := newAtomicUpdateTestManager(t, func(
		target resource.Quantity, current map[int]resource.Quantity,
	) (resource.Quantity, map[int]resource.Quantity, error) {
		return target, current, nil
	})
	manager.sync(context.Background())

	previousTotal := manager.lastReportResult.DeepCopy()
	previousNUMA := copyQuantities(manager.lastNUMAReportResult)
	previousCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
	require.True(t, ok)

	manager.numaResultApportioner = func(
		resource.Quantity, map[int]resource.Quantity,
	) (resource.Quantity, map[int]resource.Quantity, error) {
		return resource.Quantity{}, nil, errors.New("apportion failure")
	}
	manager.sync(context.Background())

	require.Equal(t, previousTotal.String(), manager.lastReportResult.String())
	require.Equal(t, quantityStrings(previousNUMA), quantityStrings(manager.lastNUMAReportResult))
	currentCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
	require.True(t, ok)
	require.Equal(t, previousCache, currentCache)
}

func TestGenericHeadroomManager_InvalidApportionmentPreservesState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		effective   string
		allocations map[int]resource.Quantity
	}{
		{
			name:      "negative effective",
			effective: "-1",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("0"),
				1: resource.MustParse("0"),
			},
		},
		{
			name:      "negative allocation",
			effective: "10",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("-1"),
				1: resource.MustParse("11"),
			},
		},
		{
			name:      "effective exceeds requested",
			effective: "11",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("6"),
				1: resource.MustParse("5"),
			},
		},
		{
			name:      "allocation exceeds numa limit",
			effective: "10",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("7"),
				1: resource.MustParse("3"),
			},
		},
		{
			name:      "missing numa key",
			effective: "6",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("6"),
			},
		},
		{
			name:      "allocation sum mismatches effective",
			effective: "10",
			allocations: map[int]resource.Quantity{
				0: resource.MustParse("6"),
				1: resource.MustParse("3"),
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager, metaCache := newAtomicUpdateTestManager(t, func(
				target resource.Quantity, current map[int]resource.Quantity,
			) (resource.Quantity, map[int]resource.Quantity, error) {
				return target, current, nil
			})
			manager.sync(context.Background())

			previousTotal := manager.lastReportResult.DeepCopy()
			previousNUMA := copyQuantities(manager.lastNUMAReportResult)
			previousCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
			require.True(t, ok)

			manager.numaResultApportioner = func(
				resource.Quantity, map[int]resource.Quantity,
			) (resource.Quantity, map[int]resource.Quantity, error) {
				return resource.MustParse(tt.effective), tt.allocations, nil
			}
			manager.sync(context.Background())

			require.Equal(t, previousTotal.String(), manager.lastReportResult.String())
			require.Equal(t, quantityStrings(previousNUMA), quantityStrings(manager.lastNUMAReportResult))
			currentCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
			require.True(t, ok)
			require.Equal(t, previousCache, currentCache)
		})
	}
}

func TestGenericHeadroomManager_ApportionerCannotMutateValidationBaseline(t *testing.T) {
	t.Parallel()

	manager, metaCache := newAtomicUpdateTestManager(t, func(
		target resource.Quantity, current map[int]resource.Quantity,
	) (resource.Quantity, map[int]resource.Quantity, error) {
		return target, current, nil
	})
	manager.sync(context.Background())

	previousTotal := manager.lastReportResult.DeepCopy()
	previousNUMA := copyQuantities(manager.lastNUMAReportResult)
	previousCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
	require.True(t, ok)

	manager.numaResultApportioner = func(
		target resource.Quantity, current map[int]resource.Quantity,
	) (resource.Quantity, map[int]resource.Quantity, error) {
		delete(current, 1)
		current[0] = target.DeepCopy()
		current[2] = resource.Quantity{}
		return target, current, nil
	}
	manager.sync(context.Background())

	require.Equal(t, previousTotal.String(), manager.lastReportResult.String())
	require.Equal(t, quantityStrings(previousNUMA), quantityStrings(manager.lastNUMAReportResult))
	currentCache, ok := metaCache.GetHeadroomEntries(string(v1.ResourceCPU))
	require.True(t, ok)
	require.Equal(t, previousCache, currentCache)
}

func TestGenericHeadroomManager_QuantityIsolation(t *testing.T) {
	t.Parallel()

	t.Run("strategy output cannot mutate committed state", func(t *testing.T) {
		t.Parallel()

		var retained map[int]resource.Quantity
		manager, _ := newAtomicUpdateTestManager(t, func(
			target resource.Quantity, current map[int]resource.Quantity,
		) (resource.Quantity, map[int]resource.Quantity, error) {
			retained = current
			return target, current, nil
		})
		manager.sync(context.Background())

		quantity := retained[0]
		quantity.Set(1)
		retained[0] = resource.MustParse("2")

		require.Equal(t, map[int]string{0: "6", 1: "4"}, quantityStrings(manager.lastNUMAReportResult))
	})

	t.Run("getter results cannot mutate committed state", func(t *testing.T) {
		t.Parallel()

		total := resource.MustParse("123456789012345678901234567890")
		numa := resource.MustParse("223456789012345678901234567890")
		manager := &GenericHeadroomManager{
			resourceName: v1.ResourceCPU,
			reportResultTransformer: func(quantity resource.Quantity) resource.Quantity {
				return quantity
			},
			lastReportResult:     &total,
			lastNUMAReportResult: map[int]resource.Quantity{0: numa},
		}

		returnedTotal, err := manager.GetAllocatable()
		require.NoError(t, err)
		returnedNUMA, err := manager.GetNumaAllocatable()
		require.NoError(t, err)

		returnedTotal.Add(resource.MustParse("123456789012345678901234567890"))
		quantity := returnedNUMA[0]
		quantity.Add(resource.MustParse("123456789012345678901234567890"))
		returnedNUMA[0] = quantity

		currentTotal, err := manager.GetAllocatable()
		require.NoError(t, err)
		currentNUMA, err := manager.GetNumaAllocatable()
		require.NoError(t, err)
		require.Zero(t, currentTotal.Cmp(resource.MustParse("123456789012345678901234567890")))
		currentNUMA0 := currentNUMA[0]
		require.Zero(t, currentNUMA0.Cmp(resource.MustParse("223456789012345678901234567890")))
	})
}

func TestGenericHeadroomManager_DefaultMemoryNUMARatioIsUnchanged(t *testing.T) {
	t.Parallel()

	advisor := &staticResourceAdvisor{subAdvisor: &staticSubResourceAdvisor{
		total: resource.MustParse("7"),
		numa: map[int]resource.Quantity{
			0: resource.MustParse("4"),
			1: resource.MustParse("3"),
		},
	}}
	manager := NewGenericHeadroomManager(
		v1.ResourceMemory,
		false,
		false,
		time.Second,
		advisor,
		metrics.DummyMetrics{},
		GenericSlidingWindowOptions{
			SlidingWindowTime: time.Second,
			MinStep:           resource.MustParse("0"),
			MaxStep:           resource.MustParse("1000"),
		},
		func() GenericReclaimOptions {
			return GenericReclaimOptions{
				EnableReclaim:                 true,
				ReservedResourceForReport:     resource.MustParse("2"),
				MinReclaimedResourceForReport: resource.MustParse("0"),
			}
		},
		generateTestMetaServer(t),
		newTestMetaCache(t),
	)

	manager.sync(context.Background())

	require.NotNil(t, manager.lastReportResult)
	require.Equal(t, int64(5), manager.lastReportResult.Value())
	require.Equal(t, map[int]string{0: "2", 1: "2"}, quantityStrings(manager.lastNUMAReportResult))
}

func TestMemoryHeadroomWindowRunUsesMemoryPolicy(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, time.Minute, time.Minute, "average")
	advisor.total.Set(50)
	advisor.numa = map[int]resource.Quantity{0: resource.MustParse("50")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool {
		_, err := m.GetNumaAllocatable()
		return err == nil
	}, time.Second, time.Millisecond)
	assertMemoryWindowReport(t, m, 50, 0)
}

func TestMemoryHeadroomWindowWaitsForFirstFullWindow(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, "average")
	for _, sample := range [][2]int64{{90, 30}, {30, 30}} {
		syncMemoryWindowSample(m, advisor, sample[0], sample[1])
		_, err := m.GetAllocatable()
		require.Error(t, err)
		_, err = m.GetCapacity()
		require.Error(t, err)
		_, err = m.GetNumaAllocatable()
		require.Error(t, err)
		_, err = m.GetNumaCapacity()
		require.Error(t, err)
		_, found := m.metaCache.GetHeadroomEntries(string(v1.ResourceMemory))
		require.False(t, found, "a partially filled window must not publish a placeholder")
	}

	// Resetting a single NUMA window keeps cold start blocked even when the node-wide
	// window and the other NUMA window reach full capacity on the next sample.
	delete(m.reportNUMASlidingWindow, 1)
	syncMemoryWindowSample(m, advisor, 30, 90)
	_, err := m.GetAllocatable()
	require.Error(t, err)
	_, found := m.metaCache.GetHeadroomEntries(string(v1.ResourceMemory))
	require.False(t, found)

	syncMemoryWindowSample(m, advisor, 30, 30)
	_, err = m.GetAllocatable()
	require.Error(t, err)

	// NUMA 0 is capped by its current sample (30), NUMA 1 by its window average ((90+30+90)/3 = 70).
	reportMemoryWindowSample(t, m, advisor, 30, 90, 30, 70)

	// Contrast with legacy CappedSmoothWindow under P90 + reserve: cold start must cap at
	// the lower of aggregated budget and current round publishable ceiling.
	p90Mgr, p90Advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, "percentile")
	original := p90Mgr.getReclaimOptions
	p90Mgr.getReclaimOptions = func() GenericReclaimOptions {
		opts := original()
		opts.ReservedResourceForReport = resource.MustParse("20")
		return opts
	}
	syncMemoryWindowSample(p90Mgr, p90Advisor, 100, 100)
	syncMemoryWindowSample(p90Mgr, p90Advisor, 100, 100)
	// P90 after 20 reserve is (90, 90), but current round after 20 reserve is (40, 40).
	reportMemoryWindowSample(t, p90Mgr, p90Advisor, 50, 50, 40, 40)
}

func TestMemoryHeadroomWindowFastDecreaseSlowRecovery(t *testing.T) {
	t.Parallel()
	for _, aggregate := range []string{"average", "percentile"} {
		aggregate := aggregate
		t.Run(aggregate, func(t *testing.T) {
			t.Parallel()
			m, advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, aggregate)
			for i := 0; i < 3; i++ {
				syncMemoryWindowSample(m, advisor, 50, 50)
			}
			assertMemoryWindowReport(t, m, 50, 50)
			reportMemoryWindowSample(t, m, advisor, 5, 5, 5, 5)
			// Even P90's jump to the largest sample gets one shared 20-byte step.
			reportMemoryWindowSample(t, m, advisor, 100, 100, 15, 15)
			reportMemoryWindowSample(t, m, advisor, 100, 100, 25, 25)
			// An increase on another NUMA cannot undo the immediate decrease or exceed its own step.
			reportMemoryWindowSample(t, m, advisor, 4, 200, 4, 45)
		})
	}
}

func TestMemoryHeadroomWindowLimitsPublishedValuesAfterReserve(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, time.Minute, time.Minute, "average")
	original := m.getReclaimOptions
	reserve, minimum := resource.MustParse("100"), resource.MustParse("0")
	m.getReclaimOptions = func() GenericReclaimOptions {
		opts := original()
		opts.ReservedResourceForReport, opts.MinReclaimedResourceForReport = reserve, minimum
		return opts
	}
	reportMemoryWindowSample(t, m, advisor, 100, 100, 50, 50)
	reserve = resource.MustParse("0")
	reportMemoryWindowSample(t, m, advisor, 100, 100, 60, 60)
	// MinStep applies only to increases; a one-byte reduction is immediate.
	reportMemoryWindowSample(t, m, advisor, 59, 59, 59, 59)
	// MinReclaimedResourceForReport acts as a floor when total >= minimum > total - reserve.
	reserve, minimum = resource.MustParse("100"), resource.MustParse("40")
	reportMemoryWindowSample(t, m, advisor, 60, 60, 20, 20)
	// Truncation remainder is never redistributed across NUMAs, and total equals sum(NUMA).
	reserve, minimum = resource.MustParse("2"), resource.MustParse("0")
	reportMemoryWindowSample(t, m, advisor, 4, 3, 2, 2)
	// Minimum cannot fabricate headroom above sampled capacity.
	minimum = resource.MustParse("100")
	reportMemoryWindowSample(t, m, advisor, 0, 1, 0, 1)

	// Dynamic reserve increase tightens published values immediately (> MaxStep) even when window is unready.
	m3, advisor3 := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, "average")
	dynReserve := resource.MustParse("0")
	orig3 := m3.getReclaimOptions
	m3.getReclaimOptions = func() GenericReclaimOptions {
		opts := orig3()
		opts.ReservedResourceForReport = dynReserve
		return opts
	}
	for i := 0; i < 3; i++ {
		syncMemoryWindowSample(m3, advisor3, 100, 100)
	}
	assertMemoryWindowReport(t, m3, 100, 100)
	m3.reportSlidingWindow = m3.newSlidingWindow()
	m3.reportNUMASlidingWindow = make(map[int]general.SmoothWindow)
	dynReserve = resource.MustParse("120")
	reportMemoryWindowSample(t, m3, advisor3, 100, 100, 40, 40)
}

func TestMemoryHeadroomWindowMinStepAndMultiNUMANetRecovery(t *testing.T) {
	t.Parallel()
	// 1. Per-NUMA MinStep and node-wide net MinStep only constrain recovery, never decreases.
	m, advisor := newTestMemoryHeadroomWindow(t, time.Minute, time.Minute, "average")
	reportMemoryWindowSample(t, m, advisor, 50, 50, 50, 50)
	// Per-NUMA increase (+9) below MinStep (10) is held back.
	reportMemoryWindowSample(t, m, advisor, 59, 59, 50, 50)
	// NUMA 0 drops by 5 immediately, while NUMA 1's +12 (>= MinStep) yields net +7 (< MinStep 10),
	// so the decrease applies immediately and NUMA 1 holds at 50.
	reportMemoryWindowSample(t, m, advisor, 45, 62, 45, 50)
	// Next round decrease is 0, so NUMA 1's +12 (>= MinStep 10, <= MaxStep 20) applies.
	reportMemoryWindowSample(t, m, advisor, 45, 62, 45, 62)
	// Negative advisor values are rejected without corrupting published baseline.
	advisor.total = resource.MustParse("-1")
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 45, 62)
	advisor.total = resource.MustParse("107")
	advisor.numa[1] = resource.MustParse("-1")
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 45, 62)

	// 2. Multi-NUMA (4 NUMAs): cap both per-NUMA increase and node-wide net increase without cross-NUMA backfill.
	cpuTopology, err := machine.GenerateDummyCPUTopology(96, 2, 4)
	require.NoError(t, err)
	metaServer4 := &metaserver.MetaServer{
		MetaAgent: &agent.MetaAgent{
			KatalystMachineInfo: &machine.KatalystMachineInfo{
				MachineInfo: &info.MachineInfo{NumCores: 96, MemoryCapacity: 500 << 30},
				CPUTopology: cpuTopology,
			},
		},
		ServiceProfilingManager: &spd.DummyServiceProfilingManager{},
	}
	conf := config.NewConfiguration()
	conf.GetDynamicConfiguration().EnableReclaim = true
	conf.HeadroomReporterSyncPeriod = time.Minute
	conf.HeadroomReporterSlidingWindowTime = time.Minute
	conf.HeadroomReporterSlidingWindowAggregateFunction = "average"
	conf.HeadroomReporterSlidingWindowMinStep[v1.ResourceMemory] = resource.MustParse("10")
	conf.HeadroomReporterSlidingWindowMaxStep[v1.ResourceMemory] = resource.MustParse("20")
	advisor4 := &staticSubResourceAdvisor{}
	mgr, err := NewMemoryHeadroomManager(metrics.DummyMetrics{}, metaServer4, newTestMetaCache(t), conf, &staticResourceAdvisor{subAdvisor: advisor4})
	require.NoError(t, err)
	m4 := mgr.(*memoryHeadroomManagerImpl)

	sync4 := func(v0, v1n, v2, v3 int64) {
		advisor4.total.Set(v0 + v1n + v2 + v3)
		advisor4.numa = map[int]resource.Quantity{
			0: *resource.NewQuantity(v0, resource.BinarySI),
			1: *resource.NewQuantity(v1n, resource.BinarySI),
			2: *resource.NewQuantity(v2, resource.BinarySI),
			3: *resource.NewQuantity(v3, resource.BinarySI),
		}
		m4.sync(context.Background())
	}
	assert4 := func(w0, w1, w2, w3 int64) {
		t.Helper()
		got, err := m4.GetNumaAllocatable()
		require.NoError(t, err)
		require.Len(t, got, 4)
		q0, q1, q2, q3 := got[0], got[1], got[2], got[3]
		require.Equal(t, []int64{w0, w1, w2, w3}, []int64{q0.Value(), q1.Value(), q2.Value(), q3.Value()})
		total, err := m4.GetAllocatable()
		require.NoError(t, err)
		require.Equal(t, w0+w1+w2+w3, total.Value())
	}

	sync4(50, 50, 50, 50)
	assert4(50, 50, 50, 50)
	// NUMA 0 drops by 10 immediately; NUMA 1 & 2 each want +50 -> capped to +20 each (sum 40),
	// then scaled to maxStep(20)+decrease(10)=30 -> +15 each, keeping net increase at +20.
	sync4(40, 100, 100, 50)
	assert4(40, 65, 65, 50)
	// NUMA 0 drops by 30 (40 -> 10) while only NUMA 1 wants +50 (65 -> 115): NUMA 1 cannot backfill
	// NUMA 0's drop beyond its own MaxStep (+20 -> 85).
	sync4(10, 115, 65, 50)
	assert4(10, 85, 65, 50)
}

func TestMemoryHeadroomWindowDoesNotRecoverFromExpiredSamples(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		afterExpiry, want int64
	}{{"decrease immediately", 2, 2}, {"hold pending recovery", 100, 4}} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, advisor := newTestMemoryHeadroomWindow(t, 300*time.Millisecond, 150*time.Millisecond, "average")
			syncMemoryWindowSample(m, advisor, 4, 4)
			reportMemoryWindowSample(t, m, advisor, 4, 4, 4, 4)
			require.Eventually(t, m.reportSlidingWindow.Empty, 3*time.Second, 10*time.Millisecond)
			reportMemoryWindowSample(t, m, advisor, tc.afterExpiry, tc.afterExpiry, tc.want, tc.want)
			reportMemoryWindowSample(t, m, advisor, 100, 100, tc.want+10, tc.want+10)
		})
	}
}

func TestMemoryHeadroomWindowPublishesZeroForIneligibleNUMAs(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, time.Minute, time.Minute, "average")
	reportMemoryWindowSample(t, m, advisor, 50, 50, 50, 50)
	advisor.total.Set(50)
	delete(advisor.numa, 1)
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 50, 0)

	// Canonical policy can succeed with no eligible NUMA.
	advisor.numa = nil
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 0, 0)
}

func TestMemoryHeadroomWindowReenableUsesFreshWindow(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, 2*time.Minute, time.Minute, "average")
	syncMemoryWindowSample(m, advisor, 50, 50)
	reportMemoryWindowSample(t, m, advisor, 50, 50, 50, 50)
	original := m.getReclaimOptions
	m.getReclaimOptions = func() GenericReclaimOptions { return GenericReclaimOptions{} }
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 0, 0)
	m.getReclaimOptions = original
	reportMemoryWindowSample(t, m, advisor, 100, 100, 0, 0)
	reportMemoryWindowSample(t, m, advisor, 100, 100, 10, 10)
}

func TestMemoryHeadroomWindowRecoveryUsesSuccessfulPublication(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, time.Minute, time.Minute, "average")
	cache := m.metaCache
	m.metaCache = failingWindowMetaCache{cache}
	advisor.total.Set(10)
	advisor.numa = map[int]resource.Quantity{0: resource.MustParse("5"), 1: resource.MustParse("5")}
	m.sync(context.Background())
	_, err := m.GetNumaAllocatable()
	require.Error(t, err)
	m.metaCache = cache
	reportMemoryWindowSample(t, m, advisor, 50, 50, 50, 50)

	m.metaCache = failingWindowMetaCache{cache}
	advisor.total.Set(200)
	advisor.numa = map[int]resource.Quantity{0: resource.MustParse("100"), 1: resource.MustParse("100")}
	m.sync(context.Background())
	assertMemoryWindowReport(t, m, 50, 50)
	m.metaCache = cache
	reportMemoryWindowSample(t, m, advisor, 100, 100, 60, 60)
}

func TestMemoryHeadroomWindowFastDropOnlyLowersAndFeedsValley(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, "average")
	// Before initialization, fastDrop must not publish or write placeholders.
	probeMemoryWindowSample(m, advisor, 10, 10)
	_, err := m.GetNumaAllocatable()
	require.Error(t, err)
	_, found := m.metaCache.GetHeadroomEntries(string(v1.ResourceMemory))
	require.False(t, found)

	for i := 0; i < 3; i++ {
		syncMemoryWindowSample(m, advisor, 50, 50)
	}
	assertMemoryWindowReport(t, m, 50, 50)

	// fastDrop only lowers NUMA 0 and leaves NUMA 1 unchanged even though its sample rose.
	probeMemoryWindowSample(m, advisor, 40, 60)
	assertMemoryWindowReport(t, m, 40, 50)
	probeMemoryWindowSample(m, advisor, 45, 45)
	assertMemoryWindowReport(t, m, 40, 45)

	// Recorded valleys feed into the window on the next sync:
	// NUMA 0 window [50, 50, 40] avg 46 (gain 6 < MinStep 10);
	// NUMA 1 window [50, 50, 45] avg 48 (gain 3 < MinStep 10).
	reportMemoryWindowSample(t, m, advisor, 50, 50, 40, 45)
}

func TestMemoryHeadroomWindowLargeFastDropResetsWindow(t *testing.T) {
	t.Parallel()
	for _, aggregate := range []string{"average", "percentile"} {
		aggregate := aggregate
		t.Run(aggregate, func(t *testing.T) {
			t.Parallel()
			m, advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, aggregate)
			for i := 0; i < 3; i++ {
				syncMemoryWindowSample(m, advisor, 50, 50)
			}
			assertMemoryWindowReport(t, m, 50, 50)

			// Drop of 30 >= MaxStep (20) resets the window.
			probeMemoryWindowSample(m, advisor, 20, 50)
			assertMemoryWindowReport(t, m, 20, 50)
			require.True(t, m.reportSlidingWindow.Empty())

			// Recovery stays paused while the new 3-sample window refills.
			reportMemoryWindowSample(t, m, advisor, 50, 50, 20, 50)
			reportMemoryWindowSample(t, m, advisor, 50, 50, 20, 50)
			// Third sample fills the window; NUMA 0 recovers by one MaxStep (20).
			reportMemoryWindowSample(t, m, advisor, 50, 50, 40, 50)
		})
	}
}

func TestMemoryHeadroomWindowSmallFastDropKeepsWindow(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, 3*time.Minute, time.Minute, "average")
	for i := 0; i < 3; i++ {
		syncMemoryWindowSample(m, advisor, 50, 50)
	}
	assertMemoryWindowReport(t, m, 50, 50)

	probeMemoryWindowSample(m, advisor, 45, 50)
	assertMemoryWindowReport(t, m, 45, 50)
	require.False(t, m.reportSlidingWindow.Empty())
}

func TestMemoryHeadroomWindowRunProbesFastDrop(t *testing.T) {
	t.Parallel()
	m, advisor := newTestMemoryHeadroomWindow(t, time.Hour, time.Hour, "average")
	advisor.total.Set(50)
	advisor.numa = map[int]resource.Quantity{0: resource.MustParse("50")}
	m.probePeriod = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool {
		_, err := m.GetNumaAllocatable()
		return err == nil
	}, time.Second, time.Millisecond)

	m.Lock()
	advisor.total.Set(10)
	advisor.numa = map[int]resource.Quantity{0: resource.MustParse("10")}
	m.Unlock()

	require.Eventually(t, func() bool {
		got, err := m.GetNumaAllocatable()
		if err != nil {
			return false
		}
		q := got[0]
		return q.Value() == 10
	}, 2*time.Second, 5*time.Millisecond)
}

func TestMemoryHeadroomWindowNetMinStepAfterScaling(t *testing.T) {
	t.Parallel()

	// 3 NUMAs via a custom 3-node topology (or 4 NUMAs where the 4th stays constant).
	cpuTopology, err := machine.GenerateDummyCPUTopology(96, 2, 4)
	require.NoError(t, err)
	metaServer := &metaserver.MetaServer{
		MetaAgent: &agent.MetaAgent{
			KatalystMachineInfo: &machine.KatalystMachineInfo{
				MachineInfo: &info.MachineInfo{NumCores: 96, MemoryCapacity: 500 << 30},
				CPUTopology: cpuTopology,
			},
		},
		ServiceProfilingManager: &spd.DummyServiceProfilingManager{},
	}
	conf := config.NewConfiguration()
	conf.GetDynamicConfiguration().EnableReclaim = true
	conf.HeadroomReporterSyncPeriod = time.Minute
	conf.HeadroomReporterSlidingWindowTime = time.Minute
	conf.HeadroomReporterSlidingWindowAggregateFunction = "average"
	conf.HeadroomReporterSlidingWindowMinStep[v1.ResourceMemory] = resource.MustParse("2")
	conf.HeadroomReporterSlidingWindowMaxStep[v1.ResourceMemory] = resource.MustParse("2")
	advisor := &staticSubResourceAdvisor{}
	mgr, err := NewMemoryHeadroomManager(metrics.DummyMetrics{}, metaServer, newTestMetaCache(t), conf, &staticResourceAdvisor{subAdvisor: advisor})
	require.NoError(t, err)
	m := mgr.(*memoryHeadroomManagerImpl)

	sync4 := func(v0, v1n, v2, v3 int64) {
		advisor.total.Set(v0 + v1n + v2 + v3)
		advisor.numa = map[int]resource.Quantity{
			0: *resource.NewQuantity(v0, resource.BinarySI),
			1: *resource.NewQuantity(v1n, resource.BinarySI),
			2: *resource.NewQuantity(v2, resource.BinarySI),
			3: *resource.NewQuantity(v3, resource.BinarySI),
		}
		m.sync(context.Background())
	}
	assert4 := func(w0, w1, w2, w3 int64) {
		t.Helper()
		got, err := m.GetNumaAllocatable()
		require.NoError(t, err)
		require.Len(t, got, 4)
		q0, q1, q2, q3 := got[0], got[1], got[2], got[3]
		require.Equal(t, []int64{w0, w1, w2, w3}, []int64{q0.Value(), q1.Value(), q2.Value(), q3.Value()})
	}

	sync4(50, 50, 50, 50)
	assert4(50, 50, 50, 50)
	// NUMA 0 drops by 1; NUMA 1 and 2 each cap to +2 (sum 4), scaled to budget 2+1=3 -> floor 1 each.
	// Post-scale net increase is (1+1)-1 = 1 < MinStep (2), so increases are withheld while drop applies.
	sync4(49, 70, 70, 50)
	assert4(49, 50, 50, 50)
}

type failingWindowMetaCache struct{ metacache.MetaCache }

func (failingWindowMetaCache) SetHeadroomEntries(string, *types.HeadroomInfo) error {
	return errors.New("headroom publication failed")
}

func newTestMemoryHeadroomWindow(t *testing.T, duration, period time.Duration, aggregate string) (*memoryHeadroomManagerImpl, *staticSubResourceAdvisor) {
	t.Helper()
	conf := config.NewConfiguration()
	conf.GetDynamicConfiguration().EnableReclaim = true
	conf.HeadroomReporterSyncPeriod = period
	conf.HeadroomReporterSlidingWindowTime = duration
	conf.HeadroomReporterSlidingWindowAggregateFunction = aggregate
	conf.HeadroomReporterSlidingWindowAggregateArguments = "90"
	conf.HeadroomReporterSlidingWindowMinStep[v1.ResourceMemory] = resource.MustParse("10")
	conf.HeadroomReporterSlidingWindowMaxStep[v1.ResourceMemory] = resource.MustParse("20")
	advisor := &staticSubResourceAdvisor{}
	manager, err := NewMemoryHeadroomManager(metrics.DummyMetrics{}, generateTestMetaServer(t), newTestMetaCache(t), conf, &staticResourceAdvisor{subAdvisor: advisor})
	require.NoError(t, err)
	return manager.(*memoryHeadroomManagerImpl), advisor
}

func reportMemoryWindowSample(t *testing.T, m *memoryHeadroomManagerImpl, advisor *staticSubResourceAdvisor, left, right, wantLeft, wantRight int64) {
	t.Helper()
	syncMemoryWindowSample(m, advisor, left, right)
	assertMemoryWindowReport(t, m, wantLeft, wantRight)
}

func syncMemoryWindowSample(m *memoryHeadroomManagerImpl, advisor *staticSubResourceAdvisor, left, right int64) {
	advisor.total.Set(left + right)
	advisor.numa = map[int]resource.Quantity{0: *resource.NewQuantity(left, resource.BinarySI), 1: *resource.NewQuantity(right, resource.BinarySI)}
	m.sync(context.Background())
}

func probeMemoryWindowSample(m *memoryHeadroomManagerImpl, advisor *staticSubResourceAdvisor, left, right int64) {
	advisor.total.Set(left + right)
	advisor.numa = map[int]resource.Quantity{0: *resource.NewQuantity(left, resource.BinarySI), 1: *resource.NewQuantity(right, resource.BinarySI)}
	m.fastDrop(context.Background())
}

func assertMemoryWindowReport(t *testing.T, m *memoryHeadroomManagerImpl, wantLeft, wantRight int64) {
	t.Helper()
	got, err := m.GetNumaAllocatable()
	require.NoError(t, err)
	q0, q1 := got[0], got[1]
	require.Len(t, got, 2)
	require.Equal(t, wantLeft, q0.Value())
	require.Equal(t, wantRight, q1.Value())
	total, err := m.GetAllocatable()
	require.NoError(t, err)
	require.Equal(t, wantLeft+wantRight, total.Value())
	cached, found := m.metaCache.GetHeadroomEntries(string(v1.ResourceMemory))
	require.True(t, found)
	require.Equal(t, float64(wantLeft+wantRight), cached.TotalHeadroom)
	require.Equal(t, map[int]float64{0: float64(wantLeft), 1: float64(wantRight)}, cached.NUMAHeadroom)
}

func newAtomicUpdateTestManager(t *testing.T, apportioner NUMAResultApportioner) (
	*GenericHeadroomManager, *metacache.MetaCacheImp,
) {
	t.Helper()

	advisor := &staticResourceAdvisor{subAdvisor: &staticSubResourceAdvisor{
		total: resource.MustParse("10"),
		numa: map[int]resource.Quantity{
			0: resource.MustParse("6"),
			1: resource.MustParse("4"),
		},
	}}
	metaCache := newTestMetaCache(t)
	manager := NewGenericHeadroomManager(
		v1.ResourceCPU,
		true,
		false,
		time.Second,
		advisor,
		metrics.DummyMetrics{},
		GenericSlidingWindowOptions{
			SlidingWindowTime: time.Second,
			MinStep:           resource.MustParse("0"),
			MaxStep:           resource.MustParse("1000"),
		},
		func() GenericReclaimOptions {
			return GenericReclaimOptions{
				EnableReclaim:                 true,
				ReservedResourceForReport:     resource.MustParse("0"),
				MinReclaimedResourceForReport: resource.MustParse("0"),
			}
		},
		generateTestMetaServer(t),
		metaCache,
		WithNUMAResultApportioner(apportioner),
	)
	return manager, metaCache
}

func quantityStrings(input map[int]resource.Quantity) map[int]string {
	output := make(map[int]string, len(input))
	for numaID, quantity := range input {
		output[numaID] = quantity.String()
	}
	return output
}
