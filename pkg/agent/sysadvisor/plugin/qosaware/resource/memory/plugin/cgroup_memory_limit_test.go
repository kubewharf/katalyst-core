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

package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	configv1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/config"
	advisorconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/advisor"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

const testGiB = int64(1 << 30)

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool          { return &v }

func newTestCgroupMemoryLimit(capacity int64, pageSize uint64, entries []advisorconfig.CgroupMemoryLimitEntryConfig, enable bool) *cgroupMemoryLimit {
	conf := config.NewConfiguration()
	conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration = &advisorconfig.CgroupMemoryLimitConfiguration{
		Enable:  enable,
		Entries: entries,
	}
	ms := &metaserver.MetaServer{
		MetaAgent: &agent.MetaAgent{
			KatalystMachineInfo: &machine.KatalystMachineInfo{
				MemoryTopology: &machine.MemoryTopology{
					NormalMemoryCapacity: uint64(capacity),
					PageSize:             int(pageSize),
				},
			},
		},
	}
	p := NewCgroupMemoryLimit(conf, nil, nil, ms, metrics.DummyMetrics{}).(*cgroupMemoryLimit)
	p.isCgroup2Fn = func() bool { return true }
	p.cgroupExistsFn = func(string) bool { return true }
	p.readCgroupMemoryFn = func(string) (cgroupMemorySnapshot, error) {
		return cgroupMemorySnapshot{}, nil
	}
	p.reclaimPaths = sets.NewString("/kubepods/offline-besteffort")
	return p
}

func TestCgroupMemoryLimitCalculationAndAlignment(t *testing.T) {
	t.Parallel()
	capacity := int64(1500)*testGiB + 1234 // not page-aligned
	p := newTestCgroupMemoryLimit(capacity, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:          "/workloads",
			DisableBehavior:     configv1alpha1.CgroupMemoryLimitDisableKeep,
			ReservedMemory:      int64Ptr(120 * testGiB),
			ReservedMemoryRatio: float64Ptr(0.10), // 1350 GiB < 1380 GiB -> wins
			MemoryMax:           int64Ptr(1400 * testGiB),
			MemoryMaxRatio:      float64Ptr(0.95),
			MemoryHighMargin:    int64Ptr(32 * testGiB), // 1350 - 32 = 1318 GiB
			MemoryHighRatio:     float64Ptr(0.97),       // 1350 * 0.97 = 1309.5 GiB -> wins
		},
	}, true)

	require.NoError(t, p.Reconcile(nil))
	advices := p.GetAdvices().ExtraEntries
	require.Len(t, advices, 1)
	require.Equal(t, "/workloads", advices[0].CgroupPath)

	wantMax := alignDown(int64(float64(capacity)*0.90), 4096)
	wantHigh := alignDown(int64(float64(wantMax)*0.97), 4096)
	require.Equal(t, strconv.FormatInt(wantMax, 10), advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
	require.Equal(t, strconv.FormatInt(wantHigh, 10), advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryHigh)])
	require.Zero(t, wantMax%4096)
	require.Zero(t, wantHigh%4096)
	require.LessOrEqual(t, wantHigh, wantMax)
}

func TestCgroupMemoryLimitOmitsMemoryHighWhenUnconfigured(t *testing.T) {
	t.Parallel()
	p := newTestCgroupMemoryLimit(1000*testGiB, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:      "/workloads",
			DisableBehavior: configv1alpha1.CgroupMemoryLimitDisableKeep,
			ReservedMemory:  int64Ptr(100 * testGiB),
		},
	}, true)

	require.NoError(t, p.Reconcile(nil))
	advices := p.GetAdvices().ExtraEntries
	require.Len(t, advices, 1)
	require.Equal(t, strconv.FormatInt(900*testGiB, 10), advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
	_, hasHigh := advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryHigh)]
	require.False(t, hasHigh)
}

func TestCgroupMemoryLimitPathConflictsAndMissingAndCgroupV1(t *testing.T) {
	t.Parallel()
	p := newTestCgroupMemoryLimit(1000*testGiB, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{CgroupPath: "/", ReservedMemory: int64Ptr(100 * testGiB)},
		{CgroupPath: "/kubepods/burstable", ReservedMemory: int64Ptr(100 * testGiB)},
		{CgroupPath: "/kubepods/offline-besteffort", ReservedMemory: int64Ptr(100 * testGiB)},
		{CgroupPath: "/workloads", ReservedMemory: int64Ptr(100 * testGiB)},
		{CgroupPath: "/workloads/sub", ReservedMemory: int64Ptr(100 * testGiB)},
		{CgroupPath: "/missing", ReservedMemory: int64Ptr(100 * testGiB)},
	}, true)
	p.cgroupExistsFn = func(rel string) bool { return rel != "/missing" }

	require.NoError(t, p.Reconcile(nil))
	advices := p.GetAdvices().ExtraEntries
	require.Len(t, advices, 1)
	require.Equal(t, "/workloads", advices[0].CgroupPath)

	// Reclaim conflict outside /kubepods is also blocked.
	p.reclaimPaths = sets.NewString("/reclaimed")
	p.conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration.Entries = []advisorconfig.CgroupMemoryLimitEntryConfig{
		{CgroupPath: "/reclaimed/child", ReservedMemory: int64Ptr(100 * testGiB)},
	}
	require.NoError(t, p.Reconcile(nil))
	require.Empty(t, p.GetAdvices().ExtraEntries)

	// Cgroup v1 is a clean no-op.
	p.isCgroup2Fn = func() bool { return false }
	p.conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration.Entries = []advisorconfig.CgroupMemoryLimitEntryConfig{
		{CgroupPath: "/workloads", ReservedMemory: int64Ptr(100 * testGiB)},
	}
	require.NoError(t, p.Reconcile(nil))
	require.Empty(t, p.GetAdvices().ExtraEntries)
}

func TestCgroupMemoryLimitGuardrailsWorkingSetShrinkStepAndFloor(t *testing.T) {
	t.Parallel()
	capacity := int64(1500) * testGiB
	// Working set = 1100Gi - 200Gi inactive_file = 900Gi; + 16Gi margin = 916Gi.
	p := newTestCgroupMemoryLimit(capacity, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:       "/workloads",
			DisableBehavior:  configv1alpha1.CgroupMemoryLimitDisableKeep,
			MemoryMax:        int64Ptr(800 * testGiB),
			MinMemoryMax:     int64Ptr(64 * testGiB),
			WorkingSetMargin: int64Ptr(16 * testGiB),
		},
	}, true)
	p.readCgroupMemoryFn = func(string) (cgroupMemorySnapshot, error) {
		return cgroupMemorySnapshot{
			currentBytes:      uint64(1100 * testGiB),
			inactiveFileBytes: uint64(200 * testGiB),
			maxBytes:          uint64(1200 * testGiB),
			hasMax:            true,
		}, nil
	}
	require.NoError(t, p.Reconcile(nil))
	require.Equal(t, strconv.FormatInt(916*testGiB, 10),
		p.GetAdvices().ExtraEntries[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])

	// Shrink rate limit smooths 1400Gi -> 1000Gi at 32Gi/cycle; grow jumps immediately.
	p2 := newTestCgroupMemoryLimit(capacity, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:             "/workloads",
			DisableBehavior:        configv1alpha1.CgroupMemoryLimitDisableKeep,
			MemoryMax:              int64Ptr(1000 * testGiB),
			MaxShrinkBytesPerCycle: int64Ptr(32 * testGiB),
		},
	}, true)
	p2.readCgroupMemoryFn = func(string) (cgroupMemorySnapshot, error) {
		return cgroupMemorySnapshot{maxBytes: uint64(1400 * testGiB), hasMax: true}, nil
	}
	require.NoError(t, p2.Reconcile(nil))
	require.Equal(t, strconv.FormatInt(1368*testGiB, 10),
		p2.GetAdvices().ExtraEntries[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
	require.NoError(t, p2.Reconcile(nil))
	require.Equal(t, strconv.FormatInt(1336*testGiB, 10),
		p2.GetAdvices().ExtraEntries[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])

	// Grow back up immediately without rate limit.
	p2.conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration.Entries[0].MemoryMax = int64Ptr(1450 * testGiB)
	require.NoError(t, p2.Reconcile(nil))
	require.Equal(t, strconv.FormatInt(1450*testGiB, 10),
		p2.GetAdvices().ExtraEntries[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])

	// MinMemoryMax floor protects when reserved exceeds capacity.
	p3 := newTestCgroupMemoryLimit(100*testGiB, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:      "/workloads",
			DisableBehavior: configv1alpha1.CgroupMemoryLimitDisableKeep,
			ReservedMemory:  int64Ptr(150 * testGiB),
			MinMemoryMax:    int64Ptr(64 * testGiB),
		},
	}, true)
	require.NoError(t, p3.Reconcile(nil))
	require.Equal(t, strconv.FormatInt(64*testGiB, 10),
		p3.GetAdvices().ExtraEntries[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
}

func TestCgroupMemoryLimitDisableBehaviorsAndReadFailure(t *testing.T) {
	t.Parallel()
	// DisableBehavior=keep emits nothing.
	p := newTestCgroupMemoryLimit(1000*testGiB, 4096, []advisorconfig.CgroupMemoryLimitEntryConfig{
		{
			CgroupPath:      "/workloads",
			Enable:          boolPtr(false),
			DisableBehavior: configv1alpha1.CgroupMemoryLimitDisableKeep,
			ReservedMemory:  int64Ptr(100 * testGiB),
		},
	}, true)
	require.NoError(t, p.Reconcile(nil))
	require.Empty(t, p.GetAdvices().ExtraEntries)

	// DisableBehavior=reset emits -1 for both memory.max and memory.high.
	p.conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration.Entries[0].DisableBehavior = configv1alpha1.CgroupMemoryLimitDisableReset
	require.NoError(t, p.Reconcile(nil))
	advices := p.GetAdvices().ExtraEntries
	require.Len(t, advices, 1)
	require.Equal(t, "-1", advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)])
	require.Equal(t, "-1", advices[0].Values[string(memoryadvisor.ControlKnobKeyMemoryHigh)])

	// Read failure fails safe (skips emitting advice and keeps no error return).
	p.conf.GetDynamicConfiguration().CgroupMemoryLimitConfiguration.Entries[0].Enable = boolPtr(true)
	p.readCgroupMemoryFn = func(string) (cgroupMemorySnapshot, error) {
		return cgroupMemorySnapshot{}, errors.New("io error")
	}
	require.NoError(t, p.Reconcile(nil))
	require.Empty(t, p.GetAdvices().ExtraEntries)
}

func TestReadCgroupV2MemorySnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1024\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 512\ninactive_file 256\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.max"), []byte("2048\n"), 0o600))

	snap, err := readCgroupV2MemorySnapshot(dir)
	require.NoError(t, err)
	require.Equal(t, cgroupMemorySnapshot{currentBytes: 1024, inactiveFileBytes: 256, maxBytes: 2048, hasMax: true}, snap)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max\n"), 0o600))
	snap, err = readCgroupV2MemorySnapshot(dir)
	require.NoError(t, err)
	require.False(t, snap.hasMax)
}
