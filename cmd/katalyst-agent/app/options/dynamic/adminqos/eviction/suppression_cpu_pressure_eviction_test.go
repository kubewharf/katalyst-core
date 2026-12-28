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

package eviction

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestSuppressionUsageCPUPressureEvictionOptions_ApplyTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(o *SuppressionUsageCPUPressureEvictionOptions)
		wantError bool
	}{
		{
			name:   "valid defaults",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {},
		},
		{
			name: "threshold met percentage NaN",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.ThresholdMetPercentage = math.NaN()
			},
			wantError: true,
		},
		{
			name: "threshold met percentage +Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.ThresholdMetPercentage = math.Inf(1)
			},
			wantError: true,
		},
		{
			name: "threshold met percentage -Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.ThresholdMetPercentage = math.Inf(-1)
			},
			wantError: true,
		},
		{
			name: "soft suppression rate threshold NaN",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftSuppressionRateThreshold = math.NaN()
			},
			wantError: true,
		},
		{
			name: "soft suppression rate threshold +Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftSuppressionRateThreshold = math.Inf(1)
			},
			wantError: true,
		},
		{
			name: "hard suppression rate threshold NaN",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.HardSuppressionRateThreshold = math.NaN()
			},
			wantError: true,
		},
		{
			name: "hard suppression rate threshold -Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.HardSuppressionRateThreshold = math.Inf(-1)
			},
			wantError: true,
		},
		{
			name: "soft cpu usage threshold NaN",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftCPUUsageThreshold = math.NaN()
			},
			wantError: true,
		},
		{
			name: "soft cpu usage threshold +Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftCPUUsageThreshold = math.Inf(1)
			},
			wantError: true,
		},
		{
			name: "hard cpu usage threshold NaN",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.HardCPUUsageThreshold = math.NaN()
			},
			wantError: true,
		},
		{
			name: "hard cpu usage threshold -Inf",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.HardCPUUsageThreshold = math.Inf(-1)
			},
			wantError: true,
		},
		{
			name: "hard suppression rate below soft",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftSuppressionRateThreshold = 10
				o.HardSuppressionRateThreshold = 5
			},
			wantError: true,
		},
		{
			name: "cpu usage threshold above one",
			mutate: func(o *SuppressionUsageCPUPressureEvictionOptions) {
				o.SoftCPUUsageThreshold = 1.5
			},
			wantError: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := NewSuppressionUsageCPUPressureEvictionOptions()
			tt.mutate(&opts)
			cfg := eviction.NewSuppressionUsageCPUPressureEvictionConfiguration()
			err := opts.ApplyTo(&cfg)
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
