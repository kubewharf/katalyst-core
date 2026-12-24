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

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestSystemEvictionPolicyDynamicConfig(t *testing.T) {
	t.Parallel()
	expr := SystemEvictionTriggerWorkloadMemPSI + " && " + SystemEvictionTriggerSystemKswapdSteal
	c := NewMemoryPressureEvictionPluginConfiguration()
	c.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{SystemEvictionPolicy: &expr}}}}}})
	require.NotNil(t, c.SystemEvictionPolicy)
	require.Equal(t, expr, *c.SystemEvictionPolicy)
	require.NotSame(t, &expr, c.SystemEvictionPolicy)

	// Omission keeps the field nil so the runtime applies its compatibility default.
	empty := NewMemoryPressureEvictionPluginConfiguration()
	empty.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{}}}}}})
	require.Nil(t, empty.SystemEvictionPolicy)

	// An explicit empty string survives as an explicit (invalid) value rather than
	// silently falling back to the default.
	blank := ""
	explicit := NewMemoryPressureEvictionPluginConfiguration()
	explicit.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{SystemEvictionPolicy: &blank}}}}}})
	require.NotNil(t, explicit.SystemEvictionPolicy)
	require.Equal(t, "", *explicit.SystemEvictionPolicy)
}

func TestSystemReclaimedEvictionPolicyDynamicConfig(t *testing.T) {
	t.Parallel()
	startup := "system-kswapd-steal"
	full := "disabled"
	for _, raw := range []string{"system-watermark && workload-mem-psi", "", "   ", "invalid"} {
		c := NewMemoryPressureEvictionPluginConfiguration()
		c.SystemReclaimedEvictionPolicy = &startup
		c.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{
			SystemEvictionPolicy: &full, SystemReclaimedEvictionPolicy: &raw,
		}}}}}})
		require.NotNil(t, c.SystemReclaimedEvictionPolicy)
		require.Equal(t, raw, *c.SystemReclaimedEvictionPolicy)
		require.NotSame(t, &raw, c.SystemReclaimedEvictionPolicy)
		require.Equal(t, full, *c.SystemEvictionPolicy)
		if raw == "" || raw == "   " || raw == "invalid" {
			_, err := ParseSystemReclaimedEvictionPolicy(*c.SystemReclaimedEvictionPolicy)
			require.Error(t, err)
		}
	}
	c := NewMemoryPressureEvictionPluginConfiguration()
	c.SystemReclaimedEvictionPolicy = &startup
	c.ApplyConfiguration(&crd.DynamicConfigCRD{})
	require.Equal(t, startup, *c.SystemReclaimedEvictionPolicy)
	c.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{}}}}}})
	require.Equal(t, startup, *c.SystemReclaimedEvictionPolicy)
	require.Nil(t, NewMemoryPressureEvictionPluginConfiguration().SystemReclaimedEvictionPolicy)
}
