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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
)

func TestEvictionNodeMetricFlags(t *testing.T) {
	t.Parallel()
	o := NewGenericEvictionOptions()
	fss := &cliflag.NamedFlagSets{}
	o.AddFlags(fss)
	require.NoError(t, fss.FlagSet("eviction").Parse([]string{
		"--eviction-node-metric-labels=scenario=node_scenario",
		"--eviction-node-metric-refresh-period=5s",
		"--eviction-node-metric-max-age=30s",
		"--eviction-node-metric-fetch-timeout=3s",
	}))
	c := evictionconfig.NewGenericEvictionConfiguration()
	require.NoError(t, o.ApplyTo(c))
	require.Equal(t, map[string]string{"scenario": "node_scenario"}, c.NodeMetricLabels)
	require.Equal(t, 5*time.Second, c.NodeMetricRefreshPeriod)
	require.Equal(t, 30*time.Second, c.NodeMetricMaxAge)
	require.Equal(t, 3*time.Second, c.NodeMetricFetchTimeout)
	o.NodeMetricLabels["scenario"] = "node_changed"
	require.Equal(t, "node_scenario", c.NodeMetricLabels["scenario"])
}

func TestEvictionNodeMetricTagLength(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		length  int
		wantErr bool
	}{
		{name: "maximum-length", length: 255},
		{name: "over-maximum", length: 256, wantErr: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tag := "node_" + strings.Repeat("a", tc.length-len("node_"))
			o := NewGenericEvictionOptions()
			fss := &cliflag.NamedFlagSets{}
			o.AddFlags(fss)
			require.NoError(t, fss.FlagSet("eviction").Parse([]string{
				"--eviction-node-metric-labels=scenario=" + tag,
			}))
			c, err := o.Config()
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, c)
				return
			}
			require.NoError(t, err)
			// The accepted boundary must be preserved, not silently truncated.
			require.Equal(t, tag, c.NodeMetricLabels["scenario"])
		})
	}
}

func TestEvictionNodeMetricValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		change func(*GenericEvictionOptions)
	}{
		{"bad-label", func(o *GenericEvictionOptions) { o.NodeMetricLabels = map[string]string{"bad key": "node_scenario"} }},
		{"bad-tag", func(o *GenericEvictionOptions) { o.NodeMetricLabels = map[string]string{"scenario": "node_bad/key"} }},
		{"reserved-tag", func(o *GenericEvictionOptions) { o.NodeMetricLabels = map[string]string{"scenario": "node_level"} }},
		{"no-prefix", func(o *GenericEvictionOptions) { o.NodeMetricLabels = map[string]string{"scenario": "qos"} }},
		{"duplicate-tag", func(o *GenericEvictionOptions) {
			o.NodeMetricLabels = map[string]string{"scenario": "node_scenario", "other": "node_scenario"}
		}},
		{"zero-refresh", func(o *GenericEvictionOptions) { o.NodeMetricRefreshPeriod = 0 }},
		{"negative-age", func(o *GenericEvictionOptions) { o.NodeMetricMaxAge = -time.Second }},
		{"zero-timeout", func(o *GenericEvictionOptions) { o.NodeMetricFetchTimeout = 0 }},
		{"age-below-refresh", func(o *GenericEvictionOptions) { o.NodeMetricMaxAge = time.Second }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := NewGenericEvictionOptions()
			o.NodeMetricLabels = map[string]string{"scenario": "node_scenario"}
			tc.change(o)
			require.Error(t, o.ApplyTo(evictionconfig.NewGenericEvictionConfiguration()))
		})
	}
	o := NewGenericEvictionOptions()
	c, err := o.Config()
	require.NoError(t, err)
	require.Empty(t, c.NodeMetricLabels)
}
