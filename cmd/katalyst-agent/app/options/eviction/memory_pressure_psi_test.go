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

package eviction

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
)

func TestMemoryPSIWorkloadFlags(t *testing.T) {
	t.Parallel()
	options := NewMemoryPressureEvictionOptions()
	config := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, options.ApplyTo(config))
	require.Equal(t, []string{"/sys/fs/cgroup/kubepods/burstable"}, config.WorkloadPaths)
	sets := &cliflag.NamedFlagSets{}
	options.AddFlags(sets)
	require.Nil(t, sets.FlagSet("memory-pressure-eviction").Lookup("workload-path"))
	require.NoError(t, sets.FlagSet("memory-pressure-eviction").Parse([]string{"--workload-paths=/cgroup/b,/cgroup/a/,/cgroup/a"}))
	require.NoError(t, options.ApplyTo(config))
	require.Equal(t, []string{"/cgroup/a", "/cgroup/b"}, config.WorkloadPaths)
	// Only the resulting Configuration is normalized; Options remain input.
	require.Equal(t, []string{"/cgroup/b", "/cgroup/a/", "/cgroup/a"}, options.WorkloadPaths)
	// An empty root list would silently disable PSI instead of failing loudly.
	options.WorkloadPaths = nil
	require.Error(t, options.ApplyTo(config))
}

func TestSystemPressureWholePodRankingFlag(t *testing.T) {
	t.Parallel()
	options := NewMemoryPressureEvictionOptions()
	sets := &cliflag.NamedFlagSets{}
	options.AddFlags(sets)
	fs := sets.FlagSet("memory-pressure-eviction")
	flag := fs.Lookup("eviction-system-pressure-use-whole-pod-ranking")
	require.NotNil(t, flag)
	require.Equal(t, "false", flag.DefValue)
	config := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, options.ApplyTo(config))
	require.False(t, config.SystemPressureUseWholePodRanking)
	for _, enabled := range []string{"true", "false"} {
		require.NoError(t, fs.Parse([]string{"--eviction-system-pressure-use-whole-pod-ranking=" + enabled}))
		require.NoError(t, options.ApplyTo(config))
		require.Equal(t, enabled == "true", config.SystemPressureUseWholePodRanking)
	}
}

func TestSystemPressureTrendDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	c := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, o.ApplyTo(c))
	require.Equal(t, eviction.SystemPressureTrendConfiguration{
		KubeletHorizon: 30 * time.Second, WatermarkHorizon: 45 * time.Second,
		MaxAge: 15 * time.Second, MaxGap: 15 * time.Second, Window: 30 * time.Second,
		MinRateBytesPerSecond: 256 << 20, MaxBytes: 32 << 30, MaxCapacityFraction: .025,
	}, c.SystemPressureTrend)
	original := c.SystemPressureTrend
	for _, invalidate := range []func(*eviction.SystemPressureTrendConfiguration){
		func(v *eviction.SystemPressureTrendConfiguration) { v.KubeletHorizon = 0 },
		func(v *eviction.SystemPressureTrendConfiguration) { v.MaxGap = v.Window + time.Second },
		func(v *eviction.SystemPressureTrendConfiguration) { v.MaxCapacityFraction = math.NaN() },
	} {
		o.SystemPressureTrend = original
		invalidate(&o.SystemPressureTrend)
		require.Error(t, o.ApplyTo(c))
		require.Equal(t, original, c.SystemPressureTrend)
	}
}

func TestHostMemoryPSIOptionsAreIndependent(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	sets := &cliflag.NamedFlagSets{}
	o.AddFlags(sets)
	flags := sets.FlagSet("memory-pressure-eviction")
	require.NoError(t, flags.Parse([]string{"--eviction-host-memory-psi-min-full-stall-fraction=0.03", "--eviction-host-memory-psi-max-age=12s"}))
	c := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, o.ApplyTo(c))
	require.Equal(t, .03, c.HostMemoryPSI.MinFullStallFraction)
	require.Equal(t, 12*time.Second, c.HostMemoryPSI.MaxAge)
	require.Equal(t, 15*time.Second, c.SystemPressureTrend.MaxAge)
	o.HostMemoryPSI.MinFullStallFraction = 1.01
	require.ErrorContains(t, o.ApplyTo(c), "invalid host memory PSI bounds")
	require.Equal(t, .03, c.HostMemoryPSI.MinFullStallFraction)
	o = NewMemoryPressureEvictionOptions()
	require.Equal(t, int64(64<<30), o.HostMemoryPSI.LowAvailableMaxBytes)
	require.Equal(t, .05, o.HostMemoryPSI.LowAvailableCapacityFraction)
	require.True(t, o.HostMemoryPSI.RequireDirectReclaim)
	o.HostMemoryPSI.LowAvailableMaxBytes = 0
	require.ErrorContains(t, o.ApplyTo(c), "invalid host memory PSI bounds")
}

func TestWorkloadMemoryPSIDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	c := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, o.ApplyTo(c))
	require.Equal(t, eviction.DefaultWorkloadMemoryPSIConfiguration(), c.WorkloadMemoryPSI)
	original := c.WorkloadMemoryPSI
	for _, mutate := range []func(*eviction.WorkloadMemoryPSIConfiguration){
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.RootLowAvailableMaxBytes = 0 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.RootLowAvailableCapacityFraction = 1.1 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.HostLowAvailableMaxBytes = -1 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.HostLowAvailableCapacityFraction = math.NaN() },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.MinPods = 0 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.MinPods = 12; w.MaxRequiredPods = 10 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.MinPressuredRatio = 0 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.LeafMinSomeStallFraction = 1.5 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.LeafMinFullStallFraction = 0 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.LeafSelfLimitUsageFraction = 0 },
		func(w *eviction.WorkloadMemoryPSIConfiguration) { w.MaxLeafErrorFraction = 1.2 },
	} {
		o.WorkloadMemoryPSI = original
		mutate(&o.WorkloadMemoryPSI)
		require.ErrorContains(t, o.ApplyTo(c), "invalid workload memory PSI bounds")
		require.Equal(t, original, c.WorkloadMemoryPSI)
	}
}

func TestMemoryPSIWorkloadPathsApplyTo(t *testing.T) {
	t.Parallel()
	for _, paths := range [][]string{{"/cgroup/a", "/cgroup/a/child"}, {"relative"}, {""}, {"/cgroup/a/../b"}, {"/", "/cgroup"}} {
		options := NewMemoryPressureEvictionOptions()
		options.WorkloadPaths = paths
		config := eviction.NewMemoryPressureEvictionPluginConfiguration()
		config.WorkloadPaths = []string{"/unchanged"}
		require.Error(t, options.ApplyTo(config))
		require.Equal(t, []string{"/unchanged"}, config.WorkloadPaths)
	}
	options := NewMemoryPressureEvictionOptions()
	options.WorkloadPaths = []string{" /cgroup/a ", "/cgroup/ab"}
	config := eviction.NewMemoryPressureEvictionPluginConfiguration()
	require.NoError(t, options.ApplyTo(config))
	require.Equal(t, []string{"/cgroup/a", "/cgroup/ab"}, config.WorkloadPaths)
}
