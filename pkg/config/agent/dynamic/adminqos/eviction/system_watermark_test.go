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

func TestSystemWatermarkFactorAQCApply(t *testing.T) {
	t.Parallel()
	c := NewMemoryPressureEvictionPluginConfiguration()
	c.SystemWatermarkReclaimedReclaimableFactor, c.SystemWatermarkFullReclaimableFactor = 0.25, 0.5
	zero := 0.0
	aqc := &configapi.AdminQoSConfiguration{Spec: configapi.AdminQoSConfigurationSpec{
		Config: configapi.AdminQoSConfig{EvictionConfig: &configapi.EvictionConfig{
			MemoryPressureEvictionConfig: &configapi.MemoryPressureEvictionConfig{SystemWatermarkReclaimedReclaimableFactor: &zero},
		}},
	}}
	c.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: aqc})
	require.Zero(t, c.SystemWatermarkReclaimedReclaimableFactor)
	require.Equal(t, 0.5, c.SystemWatermarkFullReclaimableFactor)
	*aqc.Spec.Config.EvictionConfig.MemoryPressureEvictionConfig.SystemWatermarkReclaimedReclaimableFactor = 1
	require.Zero(t, c.SystemWatermarkReclaimedReclaimableFactor, "effective value must not alias AQC")
}
