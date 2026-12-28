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

package kcc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	evictionoptions "github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/options/dynamic/adminqos/eviction"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestSystemPolicyDeletionRestoresOptionsDefaults(t *testing.T) {
	t.Parallel()
	first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
	manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
	require.NoError(t, evictionoptions.NewMemoryPressureEvictionOptions().ApplyTo(manager.defaultConfig.MemoryPressureEvictionConfiguration))
	disabled := "disabled"
	next := first.DeepCopy()
	next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = &disabled
	next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemReclaimedEvictionPolicy = &disabled
	manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: next}}
	require.NoError(t, manager.updateConfig(context.Background()))
	require.Equal(t, disabled, *manager.conf.GetDynamicConfiguration().SystemEvictionPolicy)
	require.Equal(t, disabled, *manager.conf.GetDynamicConfiguration().SystemReclaimedEvictionPolicy)
	for _, removeSection := range []bool{false, true} {
		restored := first.DeepCopy()
		restored.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = nil
		restored.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemReclaimedEvictionPolicy = nil
		if removeSection {
			restored.Spec.Config.EvictionConfig = nil
		}
		manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: restored}}
		require.NoError(t, manager.updateConfig(context.Background()))
		got := manager.conf.GetDynamicConfiguration()
		require.Equal(t, evictionconfig.DefaultSystemEvictionPolicy, *got.SystemEvictionPolicy)
		require.Equal(t, evictionconfig.DefaultSystemReclaimedEvictionPolicy, *got.SystemReclaimedEvictionPolicy)
	}
}

func TestSystemEvictionPolicyPublication(t *testing.T) {
	t.Parallel()
	psi, kswapd := evictionconfig.SystemEvictionTriggerWorkloadMemPSI, evictionconfig.SystemEvictionTriggerSystemKswapdSteal
	valid := psi + " && " + kswapd

	first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
	first.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = &valid
	manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
	manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: first}}
	require.NoError(t, manager.updateConfig(context.Background()))
	published := manager.conf.GetDynamicConfiguration()
	require.NotNil(t, published.SystemEvictionPolicy)
	require.Equal(t, valid, *published.SystemEvictionPolicy)

	// Malformed expressions are published as-is: publication does not validate the
	// expression, and the agent caches the policy error so full eviction stays off.
	// The reserved disabled operand is valid and disables full eviction without
	// changing the separate reclaimed policy.
	disabled := evictionconfig.SystemEvictionPolicyDisabled
	second := first.DeepCopy()
	second.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = &disabled
	manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: second}}
	require.NoError(t, manager.updateConfig(context.Background()))
	require.Equal(t, disabled, *manager.conf.GetDynamicConfiguration().SystemEvictionPolicy)

	// Removing the field restores the startup compatibility default, not the last value.
	legacy := first.DeepCopy()
	legacy.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = nil
	manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: legacy}}
	require.NoError(t, manager.updateConfig(context.Background()))
	require.Nil(t, manager.conf.GetDynamicConfiguration().SystemEvictionPolicy)
}

func TestSystemReclaimedEvictionPolicyPublication(t *testing.T) {
	t.Parallel()
	for _, startup := range []*string{nil, stringPointerForPolicy("system-kswapd-steal")} {
		startup := startup
		t.Run("startup", func(t *testing.T) {
			t.Parallel()
			first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
			manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
			manager.defaultConfig.SystemReclaimedEvictionPolicy = startup
			full := "disabled"
			first.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemEvictionPolicy = &full
			for _, raw := range []string{"workload-mem-psi || system-watermark", "disabled", "", "   ", "invalid"} {
				next := first.DeepCopy()
				next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemReclaimedEvictionPolicy = &raw
				manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: next}}
				require.NoError(t, manager.updateConfig(context.Background()))
				published := manager.conf.GetDynamicConfiguration()
				require.NotNil(t, published.SystemReclaimedEvictionPolicy)
				require.Equal(t, raw, *published.SystemReclaimedEvictionPolicy)
				require.NotSame(t, &raw, published.SystemReclaimedEvictionPolicy)
				require.Equal(t, full, *published.SystemEvictionPolicy)
			}
			// The loader rebuilds from startup, not from the last dynamic snapshot.
			manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: first}}
			require.NoError(t, manager.updateConfig(context.Background()))
			require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemReclaimedEvictionPolicy)
			// Keep AQC metadata for the loader while removing the eviction section.
			empty := first.DeepCopy()
			empty.Spec.Config.EvictionConfig = nil
			manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: empty}}
			require.NoError(t, manager.updateConfig(context.Background()))
			require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemReclaimedEvictionPolicy)
		})
	}
}

func TestSystemKubeletMemoryReserveOverridePublication(t *testing.T) {
	t.Parallel()
	for _, startup := range []*resource.Quantity{nil, resource.NewQuantity(8, resource.DecimalSI)} {
		first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
		manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
		manager.defaultConfig.SystemKubeletMemoryReserveOverride = startup
		for _, raw := range []string{"0Gi", "10Gi", "-1"} {
			next := first.DeepCopy()
			q := resource.MustParse(raw)
			next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemKubeletMemoryReserveOverride = &q
			manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: next}}
			require.NoError(t, manager.updateConfig(context.Background()))
			published := manager.conf.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride
			require.NotNil(t, published)
			require.Zero(t, published.Cmp(q))
			require.NotSame(t, &q, published)
		}
		manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: first}}
		require.NoError(t, manager.updateConfig(context.Background()))
		require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride)
		first.Spec.Config.EvictionConfig = nil
		manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: first}}
		require.NoError(t, manager.updateConfig(context.Background()))
		require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemKubeletMemoryReserveOverride)
	}
}

func TestSystemKubeletMemoryHardThresholdOverridePublication(t *testing.T) {
	t.Parallel()
	for _, startup := range []*string{nil, stringPointerForPolicy("500Mi")} {
		first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
		manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
		manager.defaultConfig.SystemKubeletMemoryHardThresholdOverride = startup
		for _, raw := range []string{"5%", "0%", "100%", "0Gi", "bad"} {
			next := first.DeepCopy()
			next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemKubeletMemoryHardThresholdOverride = &raw
			manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: next}}
			require.NoError(t, manager.updateConfig(context.Background()))
			got := manager.conf.GetDynamicConfiguration().SystemKubeletMemoryHardThresholdOverride
			require.NotNil(t, got)
			require.Equal(t, raw, *got)
			require.NotSame(t, &raw, got)
		}
		manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: first}}
		require.NoError(t, manager.updateConfig(context.Background()))
		require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemKubeletMemoryHardThresholdOverride)
		first.Spec.Config.EvictionConfig = nil
		require.NoError(t, manager.updateConfig(context.Background()))
		require.Equal(t, startup, manager.conf.GetDynamicConfiguration().SystemKubeletMemoryHardThresholdOverride)
	}
}

func TestSystemKubeletMemoryOverrideJSONPublication(t *testing.T) {
	t.Parallel()
	first := generateTestEvictionConfiguration(map[v1.ResourceName]float64{v1.ResourceCPU: 1.2})
	manager := constructTestDynamicConfigManager(t, "test-node", t.TempDir(), first)
	for _, raw := range []string{
		`{"systemKubeletMemoryReserveOverride":"20Gi","systemKubeletMemoryHardThresholdOverride":"5%"}`,
		`{"systemKubeletMemoryReserveOverride":"0","systemKubeletMemoryHardThresholdOverride":"500Mi"}`,
		`{}`,
	} {
		next := first.DeepCopy()
		value := next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.DeepCopy()
		// Decode into a fresh API value so deleted fields do not retain old values.
		*value = configapi.MemoryPressureEvictionConfig{}
		require.NoError(t, json.Unmarshal([]byte(raw), value))
		next.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig = value
		manager.configLoader = committedConfigurationCRDLoader{source: &crd.DynamicConfigCRD{AdminQoSConfiguration: next}}
		require.NoError(t, manager.updateConfig(context.Background()))
		published := manager.conf.GetDynamicConfiguration()
		require.Equal(t, value.SystemKubeletMemoryReserveOverride, published.SystemKubeletMemoryReserveOverride)
		require.Equal(t, value.SystemKubeletMemoryHardThresholdOverride, published.SystemKubeletMemoryHardThresholdOverride)
	}
}

func stringPointerForPolicy(value string) *string { return &value }
