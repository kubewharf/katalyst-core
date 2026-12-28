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

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestSystemActionPolicyDefaults(t *testing.T) {
	t.Parallel()
	for _, explicitEmpty := range []bool{false, true} {
		explicitEmpty := explicitEmpty
		t.Run(map[bool]string{false: "omitted", true: "explicit empty"}[explicitEmpty], func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, o.SystemEvictionPolicy)
			require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, o.SystemReclaimedEvictionPolicy)
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			fs := fss.FlagSet("eviction-memory-pressure")
			require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, fs.Lookup("eviction-system-action-policy").DefValue)
			require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, fs.Lookup("eviction-system-reclaimed-action-policy").DefValue)
			if explicitEmpty {
				require.NoError(t, fs.Parse([]string{"--eviction-system-action-policy=", "--eviction-system-reclaimed-action-policy="}))
			}
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			require.NoError(t, o.ApplyTo(c))
			require.NotNil(t, c.SystemEvictionPolicy)
			require.NotNil(t, c.SystemReclaimedEvictionPolicy)
			require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, *c.SystemEvictionPolicy)
			require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, *c.SystemReclaimedEvictionPolicy)
			// Published values must not alias mutable Options fields.
			o.SystemEvictionPolicy, o.SystemReclaimedEvictionPolicy = "disabled", "disabled"
			require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, *c.SystemEvictionPolicy)
			require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, *c.SystemReclaimedEvictionPolicy)
		})
	}
}

func TestSystemActionPolicyFlags(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"",
		"workload-mem-psi",
		"system-watermark",
		"system-watermark && (workload-mem-psi || system-kswapd-steal)",
		"workload-mem-psi && system-kswapd-steal",
		"(workload-mem-psi && system-kswapd-steal) || system-kswapd-steal",
		"disabled",
	} {
		o := NewMemoryPressureEvictionOptions()
		f := &cliflag.NamedFlagSets{}
		o.AddFlags(f)
		require.NoError(t, f.FlagSet("eviction-memory-pressure").Parse([]string{"--eviction-system-action-policy=" + raw}))
		c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
		require.NoError(t, o.ApplyTo(c), raw)
		if raw == "" {
			require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, *c.SystemEvictionPolicy)
		} else {
			require.NotNil(t, c.SystemEvictionPolicy)
			require.Equal(t, raw, *c.SystemEvictionPolicy)
		}
	}

	for _, raw := range []string{
		"workload-mem-psi &&",
		"(workload-mem-psi",
		"workload-mem-psi && system-kswapd-stel",
		"mem-psi",
		"workload-mem-psi & system-kswapd-steal",
		"!workload-mem-psi",
		"   ",
	} {
		o := NewMemoryPressureEvictionOptions()
		o.SystemEvictionPolicy = raw
		require.Error(t, o.ApplyTo(evictionconfig.NewMemoryPressureEvictionPluginConfiguration()), raw)
	}
}

func TestSystemReclaimedActionPolicyFlagRegistered(t *testing.T) {
	t.Parallel()
	o := NewMemoryPressureEvictionOptions()
	f := &cliflag.NamedFlagSets{}
	o.AddFlags(f)
	fs := f.FlagSet("eviction-memory-pressure")
	require.NoError(t, fs.Parse([]string{"--eviction-system-reclaimed-action-policy=system-watermark && workload-mem-psi"}))
	require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, fs.Lookup("eviction-system-reclaimed-action-policy").DefValue)
	require.NotContains(t, fs.Lookup("eviction-system-action-policy").Usage, "remain independent")
}

func TestSystemReclaimedActionPolicyFlags(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"", "workload-mem-psi", "system-watermark", "system-kswapd-steal",
		"workload-mem-psi || system-watermark", "system-watermark && (workload-mem-psi || system-kswapd-steal)", "disabled",
	} {
		o := NewMemoryPressureEvictionOptions()
		f := &cliflag.NamedFlagSets{}
		o.AddFlags(f)
		require.NoError(t, f.FlagSet("eviction-memory-pressure").Parse([]string{
			"--eviction-system-reclaimed-action-policy=" + raw, "--eviction-system-action-policy=disabled",
		}))
		c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
		require.NoError(t, o.ApplyTo(c))
		require.Equal(t, "disabled", *c.SystemEvictionPolicy)
		if raw == "" {
			require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, *c.SystemReclaimedEvictionPolicy)
		} else {
			require.Equal(t, raw, *c.SystemReclaimedEvictionPolicy)
			require.NotSame(t, &o.SystemReclaimedEvictionPolicy, c.SystemReclaimedEvictionPolicy)
		}
	}
	for _, raw := range []string{"   ", "unknown", "system-watermark &&", "(system-watermark", "!system-watermark"} {
		o := NewMemoryPressureEvictionOptions()
		o.SystemReclaimedEvictionPolicy = raw
		err := o.ApplyTo(evictionconfig.NewMemoryPressureEvictionPluginConfiguration())
		require.ErrorContains(t, err, "invalid system reclaimed action policy", raw)
	}
	o := NewMemoryPressureEvictionOptions()
	o.SystemEvictionPolicy = "unknown"
	o.SystemReclaimedEvictionPolicy = "disabled"
	require.ErrorContains(t, o.ApplyTo(evictionconfig.NewMemoryPressureEvictionPluginConfiguration()), "invalid system action policy")
}
