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

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestSystemWatermarkMinimumOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want int64
		bad  bool
	}{
		{"0Gi", 0, false},
		{"64Gi", 64 << 30, false},
		{"9223372036854775807", math.MaxInt64, false},
		{"-1Gi", 0, true},
		{"9223372036854775808", 0, true},
		// ParseQuantity caps oversized BinarySI quantities to MaxInt64.
		{"16Ei", math.MaxInt64, false},
		{"invalid", 0, true},
	} {
		tc := tc
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			o := NewMemoryPressureEvictionOptions()
			sets := &cliflag.NamedFlagSets{}
			o.AddFlags(sets)
			require.NoError(t, sets.FlagSet("eviction-memory-pressure").Parse([]string{
				"--eviction-system-free-memory-threshold-minimum=" + tc.raw,
			}))
			c := evictionconfig.NewMemoryPressureEvictionPluginConfiguration()
			c.SystemFreeMemoryThresholdMinimum = 7
			err := o.ApplyTo(c)
			if tc.bad {
				require.Error(t, err)
				require.Equal(t, int64(7), c.SystemFreeMemoryThresholdMinimum)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, c.SystemFreeMemoryThresholdMinimum)
			}
		})
	}
}
