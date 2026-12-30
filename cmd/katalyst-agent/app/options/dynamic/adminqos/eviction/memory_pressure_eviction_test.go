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
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cliflag "k8s.io/component-base/cli/flag"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	config "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestMemoryPressureNumaSafeFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		args         []string
		enabled      bool
		factor       float64
		times        int
		fast, normal time.Duration
	}{
		{name: "defaults", factor: 0.5, times: 3, fast: time.Second, normal: 5 * time.Second},
		{name: "explicit values", args: []string{
			"--eviction-numa-safe-available-gate-enabled=true",
			"--eviction-numa-safe-reclaimable-factor=0.25",
			"--eviction-numa-safe-available-consecutive-times=4",
			"--eviction-numa-safe-available-fast-sample-period=2s",
			"--eviction-numa-safe-available-normal-sample-period=10s",
		}, enabled: true, factor: 0.25, times: 4, fast: 2 * time.Second, normal: 10 * time.Second},
		{name: "explicit false and zero factor", args: []string{
			"--eviction-numa-safe-available-gate-enabled=false", "--eviction-numa-safe-reclaimable-factor=0",
		}, factor: 0, times: 3, fast: time.Second, normal: 5 * time.Second},
		{name: "upper factor bound", args: []string{"--eviction-numa-safe-reclaimable-factor=1"}, factor: 1, times: 3, fast: time.Second, normal: 5 * time.Second},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			if err := fss.FlagSet("eviction-memory-pressure").Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			c := config.NewMemoryPressureEvictionPluginConfiguration()
			if err := o.ApplyTo(c); err != nil {
				t.Fatal(err)
			}
			if c.NumaSafeAvailableEvictionGateEnabled != tc.enabled || c.NumaSafeReclaimableFactor != tc.factor ||
				c.NumaSafeAvailableConsecutiveTimes != tc.times || c.NumaSafeAvailableFastSamplePeriod != tc.fast || c.NumaSafeAvailableNormalSamplePeriod != tc.normal {
				t.Fatalf("NUMA safe settings do not match flags: %+v", c)
			}
		})
	}
}

func TestMemoryPressureNumaSafeInvalidFlags(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{
		"--eviction-numa-safe-reclaimable-factor=-0.1",
		"--eviction-numa-safe-reclaimable-factor=1.1",
		"--eviction-numa-safe-reclaimable-factor=NaN",
		"--eviction-numa-safe-reclaimable-factor=+Inf",
		"--eviction-numa-safe-reclaimable-factor=-Inf",
		"--eviction-numa-safe-available-consecutive-times=0",
		"--eviction-numa-safe-available-consecutive-times=-1",
		"--eviction-numa-safe-available-fast-sample-period=0s",
		"--eviction-numa-safe-available-fast-sample-period=-1s",
		"--eviction-numa-safe-available-normal-sample-period=0s",
		"--eviction-numa-safe-available-normal-sample-period=-1s",
	} {
		arg := arg
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			if err := fss.FlagSet("eviction-memory-pressure").Parse([]string{arg}); err != nil {
				t.Fatal(err)
			}
			c := config.NewMemoryPressureEvictionPluginConfiguration()
			before := *c
			if err := o.ApplyTo(c); err == nil {
				t.Fatal("invalid flag accepted even with gate disabled")
			}
			if !reflect.DeepEqual(before, *c) {
				t.Fatal("invalid options partially modified configuration")
			}
		})
	}
}

func TestMemoryPressureNumaSafeAQCOverridesFlags(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	fss := &cliflag.NamedFlagSets{}
	o.AddFlags(fss)
	if err := fss.FlagSet("eviction-memory-pressure").Parse([]string{
		"--eviction-numa-safe-available-gate-enabled=true", "--eviction-numa-safe-reclaimable-factor=0.25",
		"--eviction-numa-safe-available-consecutive-times=4", "--eviction-numa-safe-available-fast-sample-period=2s",
		"--eviction-numa-safe-available-normal-sample-period=10s",
	}); err != nil {
		t.Fatal(err)
	}
	c := config.NewMemoryPressureEvictionPluginConfiguration()
	if err := o.ApplyTo(c); err != nil {
		t.Fatal(err)
	}
	aqc := &configapi.AdminQoSConfiguration{}
	aqc.Spec.Config.EvictionConfig = &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{}}
	dc := &crd.DynamicConfigCRD{AdminQoSConfiguration: aqc}
	before := *c
	c.ApplyConfiguration(dc)
	if !reflect.DeepEqual(before, *c) {
		t.Fatal("absent AQC values replaced startup settings")
	}
	enabled, factor, times := false, 0.0, 6
	mem := aqc.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig
	mem.NumaSafeAvailableEvictionGateEnabled = &enabled
	mem.NumaSafeReclaimableFactor = &factor
	mem.NumaSafeAvailableConsecutiveTimes = &times
	mem.NumaSafeAvailableFastSamplePeriod = &metav1.Duration{Duration: time.Second}
	mem.NumaSafeAvailableNormalSamplePeriod = &metav1.Duration{Duration: 20 * time.Second}
	c.ApplyConfiguration(dc)
	if c.NumaSafeAvailableEvictionGateEnabled || c.NumaSafeReclaimableFactor != 0 || c.NumaSafeAvailableConsecutiveTimes != 6 ||
		c.NumaSafeAvailableFastSamplePeriod != time.Second || c.NumaSafeAvailableNormalSamplePeriod != 20*time.Second {
		t.Fatalf("AQC did not override startup settings: %+v", c)
	}
}
