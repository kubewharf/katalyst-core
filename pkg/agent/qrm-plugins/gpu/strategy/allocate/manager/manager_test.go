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

package manager

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/accompanyresource"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/canonical"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate/strategies/virtual_gpu"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
)

func TestStrategyManager(t *testing.T) {
	t.Parallel()

	manager := NewStrategyManager(&qrm.GPUQRMPluginConfig{})

	registerDefaultStrategies(manager)

	// Test default strategy
	assert.Equal(t, "default", manager.defaultStrategy)

	// Test setting default strategy
	err := manager.SetDefaultStrategy("test-allocation")
	assert.Error(t, err) // Should fail because test-allocation is not registered yet

	// Test registering strategy for resource
	err = manager.RegisterStrategyForResource("test-resource", "test-allocation")
	assert.Error(t, err) // Should fail because test-allocation is not registered yet

	err = manager.RegisterGenericAllocationStrategy("test-allocation", []string{virtual_gpu.StrategyNameVirtualGPU},
		virtual_gpu.StrategyNameVirtualGPU, canonical.StrategyNameCanonical)
	assert.NoError(t, err)

	// Now test registering strategy for resource
	err = manager.RegisterStrategyForResource("test-resource", "test-allocation")
	assert.NoError(t, err)

	// Test getting strategy for resource
	strategyName := manager.GetStrategyForResource("test-resource")
	assert.Equal(t, "test-allocation", strategyName)

	// Test getting default strategy for non-existent resource
	strategyName = manager.GetStrategyForResource("non-existent-resource")
	assert.Equal(t, "default", strategyName)
}

func TestAccompanyResourceFilterRegistration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  *qrm.GPUQRMPluginConfig
		want bool
	}{
		{name: "nil config"},
		{name: "disabled", cfg: &qrm.GPUQRMPluginConfig{}},
		{name: "enabled", cfg: &qrm.GPUQRMPluginConfig{EnableHybridAccompanyResourceAllocation: true}, want: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			manager := NewStrategyManager(tt.cfg)
			registerDefaultStrategies(manager)
			_, err := manager.GetFilteringStrategy(accompanyresource.StrategyNameAccompanyResource)
			if tt.want {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			_, err = manager.GetBindingStrategy(accompanyresource.StrategyNameAccompanyResource)
			require.NoError(t, err)
		})
	}
}
