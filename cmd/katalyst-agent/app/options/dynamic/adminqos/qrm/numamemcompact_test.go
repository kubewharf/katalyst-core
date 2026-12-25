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

package qrm

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	dynamicqrm "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/qrm"
)

func TestNumaMemCompactOptionsDefaultsAndFlags(t *testing.T) {
	t.Parallel()

	as := require.New(t)
	options := NewNumaMemCompactOptions()
	as.False(options.EnableNumaMemCompact)
	as.False(options.EnableNumaMemCompactDropCache)
	as.Equal(3, options.NumaMemCompactDropCacheValue)
	as.True(options.EnablePeriodicNumaMemCompact)
	as.Equal(1800*time.Second, options.NumaMemCompactInterval)
	as.Equal(5.0, options.THPUnusableIndexDegradedThreshold)

	fss := cliflag.NamedFlagSets{}
	options.AddFlags(&fss)
	fs := fss.FlagSet("memory_resource_plugin")
	as.NotNil(fs.Lookup("qrm-memory-enable-numa-mem-compact"))
	as.Equal("false", fs.Lookup("qrm-memory-enable-numa-mem-compact-drop-cache").DefValue)
	as.Equal("3", fs.Lookup("qrm-memory-numa-mem-compact-drop-cache-value").DefValue)
	as.NotNil(fs.Lookup("qrm-memory-enable-periodic-numa-mem-compact"))
	as.NotNil(fs.Lookup("qrm-memory-numa-mem-compact-interval"))
	as.NotNil(fs.Lookup("qrm-memory-numa-mem-compact-thp-unusable-index-degraded-threshold"))
	as.NoError(fs.Parse([]string{
		"--qrm-memory-enable-numa-mem-compact=true",
		"--qrm-memory-enable-numa-mem-compact-drop-cache=true",
		"--qrm-memory-numa-mem-compact-drop-cache-value=2",
		"--qrm-memory-enable-periodic-numa-mem-compact=false",
		"--qrm-memory-numa-mem-compact-interval=3600s",
		"--qrm-memory-numa-mem-compact-thp-unusable-index-degraded-threshold=15.5",
	}))

	conf := dynamicqrm.NewNumaMemCompactConfiguration()
	as.NoError(options.ApplyTo(conf))
	as.True(conf.EnableNumaMemCompact)
	as.True(conf.EnableNumaMemCompactDropCache)
	as.Equal(2, conf.NumaMemCompactDropCacheValue)
	as.False(conf.EnablePeriodicNumaMemCompact)
	as.Equal(3600*time.Second, conf.NumaMemCompactInterval)
	as.Equal(15.5, conf.THPUnusableIndexDegradedThreshold)
}

func TestNumaMemCompactOptionsDropCacheValue(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		args      []string
		wantValue int
		wantError bool
	}{
		{name: "default", wantValue: 3},
		{name: "page cache", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=1"}, wantValue: 1},
		{name: "slab", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=2"}, wantValue: 2},
		{name: "both", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=3"}, wantValue: 3},
		{name: "negative", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=-1"}, wantError: true},
		{name: "zero", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=0"}, wantError: true},
		{name: "above range", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=4"}, wantError: true},
		{name: "extra bits", args: []string{"--qrm-memory-numa-mem-compact-drop-cache-value=7"}, wantError: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			options := NewNumaMemCompactOptions()
			options.EnableNumaMemCompact = true
			fss := cliflag.NamedFlagSets{}
			options.AddFlags(&fss)
			require.NoError(t, fss.FlagSet("memory_resource_plugin").Parse(tt.args))
			conf := dynamicqrm.NewNumaMemCompactConfiguration()
			before := *conf
			err := options.ApplyTo(conf)
			if tt.wantError {
				require.ErrorContains(t, err, "must be one of 1, 2, 3")
				require.Equal(t, before, *conf, "invalid options must not partially modify the configuration")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantValue, conf.NumaMemCompactDropCacheValue)
		})
	}
}

func TestNumaMemCompactOptionsClamp(t *testing.T) {
	t.Parallel()

	as := require.New(t)

	// A positive but too-small interval is clamped up to the minimum.
	options := NewNumaMemCompactOptions()
	options.NumaMemCompactInterval = 5 * time.Second
	conf := dynamicqrm.NewNumaMemCompactConfiguration()
	as.NoError(options.ApplyTo(conf))
	as.Equal(600*time.Second, conf.NumaMemCompactInterval)

	// A non-positive interval falls back to the default instead of acting as a switch.
	options = NewNumaMemCompactOptions()
	options.NumaMemCompactInterval = 0
	conf = dynamicqrm.NewNumaMemCompactConfiguration()
	as.NoError(options.ApplyTo(conf))
	as.Equal(1800*time.Second, conf.NumaMemCompactInterval)

	options = NewNumaMemCompactOptions()
	options.THPUnusableIndexDegradedThreshold = -1
	conf = dynamicqrm.NewNumaMemCompactConfiguration()
	as.NoError(options.ApplyTo(conf))
	as.Equal(0.0, conf.THPUnusableIndexDegradedThreshold)

	options = NewNumaMemCompactOptions()
	options.THPUnusableIndexDegradedThreshold = 101
	conf = dynamicqrm.NewNumaMemCompactConfiguration()
	as.NoError(options.ApplyTo(conf))
	as.Equal(100.0, conf.THPUnusableIndexDegradedThreshold)
}
