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

package dynamic

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	apiconfig "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestConfigurationApplyConfigurationNumaMemCompact(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		value     int64
		enabled   bool
		wantValue int
	}{
		{name: "page cache", value: 1, enabled: true, wantValue: 1},
		{name: "reclaimable slab", value: 2, enabled: true, wantValue: 2},
		{name: "both caches", value: 3, enabled: true, wantValue: 3},
		{name: "negative", value: -1, enabled: true, wantValue: 2},
		{name: "zero", value: 0, enabled: true, wantValue: 2},
		{name: "above range", value: 4, enabled: true, wantValue: 2},
		{name: "large value", value: 1<<32 + 1, enabled: true, wantValue: 2},
		{name: "max int64", value: 1<<63 - 1, enabled: true, wantValue: 2},
		{name: "invalid while disabled", value: 4, wantValue: 2},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			conf := NewConfiguration()
			conf.EnableNumaMemCompactDropCache = true
			conf.NumaMemCompactDropCacheValue = 2
			enableCompact := true
			conf.ApplyConfiguration(&crd.DynamicConfigCRD{
				AdminQoSConfiguration: &apiconfig.AdminQoSConfiguration{
					Spec: apiconfig.AdminQoSConfigurationSpec{
						Config: apiconfig.AdminQoSConfig{
							EvictionConfig: &apiconfig.EvictionConfig{
								ReclaimedResourcesEvictionConfig: &apiconfig.ReclaimedResourcesEvictionConfig{
									EvictionThreshold: map[v1.ResourceName]float64{v1.ResourceCPU: 1.8},
								},
							},
							QRMPluginConfig: &apiconfig.QRMPluginConfig{
								MemoryPluginConfig: &apiconfig.MemoryPluginConfig{
									NumaMemCompactConfig: &apiconfig.NumaMemCompactConfig{
										EnableNumaMemCompact:          &enableCompact,
										EnableNumaMemCompactDropCache: &tt.enabled,
										NumaMemCompactDropCacheValue:  &tt.value,
									},
								},
							},
						},
					},
				},
			})
			require.True(t, conf.EnableNumaMemCompact)
			require.Equal(t, tt.enabled, conf.EnableNumaMemCompactDropCache)
			require.Equal(t, tt.wantValue, conf.NumaMemCompactDropCacheValue)
			require.Equal(t, 1.8, conf.EvictionThreshold[v1.ResourceCPU], "invalid cache selections must not block other settings")
		})
	}
}
