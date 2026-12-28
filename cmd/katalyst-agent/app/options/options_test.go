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

package options

import (
	"testing"

	"github.com/spf13/pflag"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"
)

func TestReservedUnderlayIPsStartupConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		want    int64
		wantErr bool
	}{
		{"default", nil, 10, false},
		{"custom", []string{"--reserved-underlay-ips=15"}, 15, false},
		{"zero", []string{"--reserved-underlay-ips=0"}, 0, false},
		{"negative", []string{"--reserved-underlay-ips=-1"}, 0, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			require.NoError(t, fss.FlagSet("network_resource_plugin").Parse(tc.args))
			conf, err := o.Config()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, conf.GetDynamicConfiguration().CNIConfiguration.ReservedUnderlayIPs)
		})
	}
}

func TestOptionsInheritStartupDisableRDTToDynamicConfig(t *testing.T) {
	t.Parallel()
	options := NewOptions()
	fss := cliflag.NamedFlagSets{}
	options.AddFlags(&fss)
	require.NoError(t, fss.FlagSet("dynamic-qrm").Parse([]string{"--disable-rdt=true"}))

	conf, err := options.Config()
	require.NoError(t, err)
	require.True(t, conf.GetDynamicConfiguration().RDTConfig.DisableRDT)
}

func TestHostMemoryPSICadenceValidationRequiresOptIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, period, gap, window string
		wantErr                           bool
	}{
		{"default", "host-memory-psi", "9", "15s", "30s", false},
		{"no room in max gap", "host-memory-psi", "15", "15s", "40s", true},
		{"no room for two intervals", "system-watermark || host-memory-psi", "12", "15s", "24s", true},
		{"legacy longer period without host PSI", "system-watermark", "20", "15s", "30s", false},
		{"longer period and adjusted bounds", "host-memory-psi", "20", "25s", "50s", false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewOptions()
			sets := &cliflag.NamedFlagSets{}
			o.AddFlags(sets)
			flags := pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
			for _, fs := range sets.FlagSets {
				flags.AddFlagSet(fs)
			}
			require.NoError(t, flags.Parse([]string{
				"--eviction-system-action-policy=" + tc.policy,
				"--eviction-system-pressure-sync-period=" + tc.period, "--eviction-host-memory-psi-max-gap=" + tc.gap,
				"--eviction-host-memory-psi-window=" + tc.window,
			}))
			_, err := o.Config()
			if tc.wantErr {
				require.ErrorContains(t, err, "system pressure sync period")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
