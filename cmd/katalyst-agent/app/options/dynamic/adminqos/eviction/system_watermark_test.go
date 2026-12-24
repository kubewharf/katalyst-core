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
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestSystemPressureTrendFlags(t *testing.T) {
	t.Parallel()
	const kubelet = "--eviction-enable-system-kubelet-memory-trend="
	const watermark = "--eviction-enable-system-watermark-trend="
	for _, tc := range []struct {
		name               string
		args               []string
		kubelet, watermark bool
		invalid            bool
	}{
		{name: "defaults"},
		{name: "kubelet only", args: []string{kubelet + "true", watermark + "false"}, kubelet: true},
		{name: "watermark only", args: []string{kubelet + "false", watermark + "true"}, watermark: true},
		{name: "invalid bool", args: []string{watermark + "maybe"}, invalid: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			sets := &cliflag.NamedFlagSets{}
			o.AddFlags(sets)
			flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
			flags.AddFlagSet(sets.FlagSet("eviction-memory-pressure"))
			err := flags.Parse(tc.args)
			if tc.invalid {
				require.ErrorContains(t, err, "invalid argument")
				return
			}
			require.NoError(t, err)
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			require.NoError(t, o.ApplyTo(c))
			require.Equal(t, tc.kubelet, c.EnableSystemKubeletMemoryTrend)
			require.Equal(t, tc.watermark, c.EnableSystemWatermarkTrend)
		})
	}
}

func TestSystemWatermarkFactorOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reclaimed, full string
		bad             bool
	}{
		{"0", "0", false},
		{"0.25", "0.5", false},
		{"1", "1", false},
		{"0.5", "0.25", false},
		{"2", "0", true},
		{"-1", "0", true},
		{"0", "2", true},
		{"NaN", "1", true},
		{"0", "+Inf", true},
	} {
		tc := tc
		t.Run(tc.reclaimed+"/"+tc.full, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			require.Zero(t, o.SystemWatermarkReclaimedReclaimableFactor)
			require.Zero(t, o.SystemWatermarkFullReclaimableFactor)
			sets := &cliflag.NamedFlagSets{}
			o.AddFlags(sets)
			fs := sets.FlagSet("eviction-memory-pressure")
			require.NoError(t, fs.Parse([]string{
				"--eviction-system-watermark-reclaimed-reclaimable-factor=" + tc.reclaimed,
				"--eviction-system-watermark-full-reclaimable-factor=" + tc.full,
			}))
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			err := o.ApplyTo(c)
			require.Equal(t, tc.bad, err != nil)
			if !tc.bad {
				require.Equal(t, o.SystemWatermarkReclaimedReclaimableFactor, c.SystemWatermarkReclaimedReclaimableFactor)
				require.Equal(t, o.SystemWatermarkFullReclaimableFactor, c.SystemWatermarkFullReclaimableFactor)
			}
		})
	}
}
