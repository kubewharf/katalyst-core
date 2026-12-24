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

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"
	kubeleteviction "k8s.io/kubernetes/pkg/kubelet/eviction"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestKubeletMemoryOldOverrideNamesRemoved(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	fss := &cliflag.NamedFlagSets{}
	o.AddFlags(fss)
	fs := fss.FlagSet("eviction-memory-pressure")
	require.Nil(t, fs.Lookup("eviction-system-kubelet-memory-reserve"))
	require.Nil(t, fs.Lookup("eviction-system-kubelet-memory-hard-threshold"))
	require.NotNil(t, fs.Lookup("eviction-system-kubelet-memory-reserve-override"))
	require.NotNil(t, fs.Lookup("eviction-system-kubelet-memory-hard-threshold-override"))
}

func TestKubeletMemoryHardThresholdFlagContract(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		raw string
		bad bool
	}{
		{},
		{raw: "500Mi"},
		{raw: "5%"},
		{raw: "0%"},
		{raw: "100%"},
		{raw: "0Gi", bad: true},
		{raw: "-1", bad: true},
		{raw: "NaN%", bad: true},
		{raw: "101%", bad: true},
		{raw: "bad", bad: true},
	} {
		tt := tt
		t.Run(tt.raw, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			if tt.raw != "" {
				require.NoError(t, fss.FlagSet("eviction-memory-pressure").Parse([]string{"--eviction-system-kubelet-memory-hard-threshold-override=" + tt.raw}))
			}
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			err := o.ApplyTo(c)
			require.Equal(t, tt.bad, err != nil)
			if err == nil {
				if tt.raw == "" {
					require.Nil(t, c.SystemKubeletMemoryHardThresholdOverride)
				} else {
					require.Equal(t, tt.raw, *c.SystemKubeletMemoryHardThresholdOverride)
				}
			}
		})
	}
}

func TestKubeletMemoryHardThresholdMatchesKubelet(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"500Mi", "5%", "0%", "100%", "0.0%", "100.0%", "0Gi", "-1", "101%", "bad"} {
		actual, ignored, err := evictionconfig.ParseKubeletMemoryHardThreshold(raw)
		expected, kerr := kubeleteviction.ParseThresholdConfig(nil, map[string]string{"memory.available": raw}, nil, nil, nil)
		require.Equal(t, kerr != nil, err != nil, raw)
		if err == nil {
			require.Equal(t, len(expected) == 0, ignored, raw)
			if !ignored {
				require.Equal(t, expected[0].Value, actual, raw)
			}
		}
	}
}

func TestKubeletMemoryReserveFlagContract(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		value           string
		nilReserve, bad bool
	}{
		{nilReserve: true}, {value: "0Gi"}, {value: "10Gi"}, {value: "-0.1", bad: true}, {value: "invalid", bad: true}, {value: "9223372036854775808", bad: true},
	} {
		tt := tt
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			args := []string{"--eviction-system-action-policy=kubelet-allocatable-memory"}
			if tt.value != "" {
				args = append(args, "--eviction-system-kubelet-memory-reserve-override="+tt.value)
			}
			require.NoError(t, fss.FlagSet("eviction-memory-pressure").Parse(args))
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			err := o.ApplyTo(c)
			require.Equal(t, tt.bad, err != nil)
			if err == nil {
				require.Equal(t, tt.nilReserve, c.SystemKubeletMemoryReserveOverride == nil)
			}
		})
	}
}
