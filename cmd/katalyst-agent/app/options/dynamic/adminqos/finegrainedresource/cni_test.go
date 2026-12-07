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

package finegrainedresource

import (
	"testing"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	finegrainedresourceconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/finegrainedresource"
)

func TestCNIOptionsReservedUnderlayIPs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		want    int64
		wantErr bool
	}{
		{"default", nil, 10, false},
		{"zero", []string{"--reserved-underlay-ips=0"}, 0, false},
		{"custom", []string{"--reserved-underlay-ips=20"}, 20, false},
		{"negative", []string{"--reserved-underlay-ips=-1"}, -1, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewCNIOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			fs := fss.FlagSet("network_resource_plugin")
			require.NotNil(t, fs.Lookup("reserved-underlay-ips"))
			require.NoError(t, fs.Parse(tc.args))
			require.Equal(t, tc.want, o.ReservedUnderlayIPs)

			cniConf := finegrainedresourceconfig.NewCNIConfiguration()
			err := o.ApplyTo(cniConf)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cniConf.ReservedUnderlayIPs)
		})
	}
}
