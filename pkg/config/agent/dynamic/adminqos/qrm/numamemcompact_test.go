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

	apiconfig "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestNumaMemCompactConfigurationApplyConfiguration(t *testing.T) {
	t.Parallel()

	as := require.New(t)
	enableNumaCompact := true
	enableDropCache := true
	dropCacheValue := int64(2)
	enablePeriodicNumaCompact := false
	intervalSeconds := int64(900)
	degradedThreshold := 12.5

	// A freshly constructed configuration applies the static defaults.
	defaultConf := NewNumaMemCompactConfiguration()
	as.False(defaultConf.EnableNumaMemCompactDropCache)
	as.Equal(3, defaultConf.NumaMemCompactDropCacheValue)
	as.True(defaultConf.EnablePeriodicNumaMemCompact)
	as.Equal(defaultNumaMemCompactInterval, defaultConf.NumaMemCompactInterval)
	as.Equal(defaultTHPUnusableIndexDegradedThreshold, defaultConf.THPUnusableIndexDegradedThreshold)

	conf := NewNumaMemCompactConfiguration()
	conf.NumaMemCompactDropCacheValue = 1
	conf.ApplyConfiguration(&crd.DynamicConfigCRD{
		AdminQoSConfiguration: &apiconfig.AdminQoSConfiguration{
			Spec: apiconfig.AdminQoSConfigurationSpec{
				Config: apiconfig.AdminQoSConfig{
					QRMPluginConfig: &apiconfig.QRMPluginConfig{
						MemoryPluginConfig: &apiconfig.MemoryPluginConfig{
							NumaMemCompactConfig: &apiconfig.NumaMemCompactConfig{
								EnableNumaMemCompact:              &enableNumaCompact,
								EnableNumaMemCompactDropCache:     &enableDropCache,
								NumaMemCompactDropCacheValue:      &dropCacheValue,
								EnablePeriodicNumaMemCompact:      &enablePeriodicNumaCompact,
								NumaMemCompactIntervalSeconds:     &intervalSeconds,
								THPUnusableIndexDegradedThreshold: &degradedThreshold,
							},
						},
					},
				},
			},
		},
	})

	as.True(conf.EnableNumaMemCompact)
	as.True(conf.EnableNumaMemCompactDropCache)
	as.Equal(2, conf.NumaMemCompactDropCacheValue)
	as.False(conf.EnablePeriodicNumaMemCompact)
	as.Equal(900*time.Second, conf.NumaMemCompactInterval)
	as.Equal(12.5, conf.THPUnusableIndexDegradedThreshold)
}

func TestNumaMemCompactConfigurationInvalidDropCacheValue(t *testing.T) {
	t.Parallel()

	enableNumaCompact := true
	enableDropCache := true
	dropCacheValue := int64(4)
	enablePeriodicNumaCompact := false
	intervalSeconds := int64(900)
	degradedThreshold := 12.5
	input := &crd.DynamicConfigCRD{
		AdminQoSConfiguration: &apiconfig.AdminQoSConfiguration{
			Spec: apiconfig.AdminQoSConfigurationSpec{
				Config: apiconfig.AdminQoSConfig{
					QRMPluginConfig: &apiconfig.QRMPluginConfig{
						MemoryPluginConfig: &apiconfig.MemoryPluginConfig{
							NumaMemCompactConfig: &apiconfig.NumaMemCompactConfig{
								EnableNumaMemCompact:              &enableNumaCompact,
								EnableNumaMemCompactDropCache:     &enableDropCache,
								NumaMemCompactDropCacheValue:      &dropCacheValue,
								EnablePeriodicNumaMemCompact:      &enablePeriodicNumaCompact,
								NumaMemCompactIntervalSeconds:     &intervalSeconds,
								THPUnusableIndexDegradedThreshold: &degradedThreshold,
							},
						},
					},
				},
			},
		},
	}
	conf := NewNumaMemCompactConfiguration()
	conf.ApplyConfiguration(input)
	require.Equal(t, 3, conf.NumaMemCompactDropCacheValue)
	require.True(t, conf.EnableNumaMemCompact)
	require.True(t, conf.EnableNumaMemCompactDropCache)
	require.False(t, conf.EnablePeriodicNumaMemCompact)
	require.Equal(t, 900*time.Second, conf.NumaMemCompactInterval)
	require.Equal(t, 12.5, conf.THPUnusableIndexDegradedThreshold)

	conf.NumaMemCompactDropCacheValue = 1
	conf.ApplyConfiguration(input)
	require.Equal(t, 1, conf.NumaMemCompactDropCacheValue)
}

func TestNumaMemCompactConfigurationPeriodicDefaultsToEnabled(t *testing.T) {
	t.Parallel()

	enableNumaCompact := true
	conf := NewNumaMemCompactConfiguration()
	conf.EnableNumaMemCompactDropCache = true
	conf.NumaMemCompactDropCacheValue = 1
	conf.ApplyConfiguration(&crd.DynamicConfigCRD{
		AdminQoSConfiguration: &apiconfig.AdminQoSConfiguration{
			Spec: apiconfig.AdminQoSConfigurationSpec{
				Config: apiconfig.AdminQoSConfig{
					QRMPluginConfig: &apiconfig.QRMPluginConfig{
						MemoryPluginConfig: &apiconfig.MemoryPluginConfig{
							NumaMemCompactConfig: &apiconfig.NumaMemCompactConfig{
								EnableNumaMemCompact: &enableNumaCompact,
							},
						},
					},
				},
			},
		},
	})

	as := require.New(t)
	as.True(conf.EnableNumaMemCompact)
	as.True(conf.EnableNumaMemCompactDropCache)
	as.Equal(1, conf.NumaMemCompactDropCacheValue)
	as.True(conf.EnablePeriodicNumaMemCompact)
	as.Equal(defaultNumaMemCompactInterval, conf.NumaMemCompactInterval)
}

func TestNumaMemCompactConfigurationIntervalClamp(t *testing.T) {
	t.Parallel()

	applyInterval := func(seconds int64) time.Duration {
		conf := NewNumaMemCompactConfiguration()
		conf.ApplyConfiguration(&crd.DynamicConfigCRD{
			AdminQoSConfiguration: &apiconfig.AdminQoSConfiguration{
				Spec: apiconfig.AdminQoSConfigurationSpec{
					Config: apiconfig.AdminQoSConfig{
						QRMPluginConfig: &apiconfig.QRMPluginConfig{
							MemoryPluginConfig: &apiconfig.MemoryPluginConfig{
								NumaMemCompactConfig: &apiconfig.NumaMemCompactConfig{
									NumaMemCompactIntervalSeconds: &seconds,
								},
							},
						},
					},
				},
			},
		})
		return conf.NumaMemCompactInterval
	}

	as := require.New(t)
	// A positive interval below the minimum is clamped up to the minimum.
	as.Equal(minNumaMemCompactInterval, applyInterval(1))
	as.Equal(minNumaMemCompactInterval, applyInterval(599))
	// At or above the minimum is kept as configured.
	as.Equal(minNumaMemCompactInterval, applyInterval(600))
	as.Equal(1200*time.Second, applyInterval(1200))
	// A non-positive interval falls back to the default; the periodic switch controls enablement.
	as.Equal(defaultNumaMemCompactInterval, applyInterval(0))
	as.Equal(defaultNumaMemCompactInterval, applyInterval(-5))
}

func TestClampTHPUnusableIndexDegradedThreshold(t *testing.T) {
	t.Parallel()

	as := require.New(t)
	as.Equal(0.0, ClampTHPUnusableIndexDegradedThreshold(-1))
	as.Equal(0.0, ClampTHPUnusableIndexDegradedThreshold(0))
	as.Equal(10.0, ClampTHPUnusableIndexDegradedThreshold(10))
	as.Equal(100.0, ClampTHPUnusableIndexDegradedThreshold(100))
	as.Equal(100.0, ClampTHPUnusableIndexDegradedThreshold(101))
}
