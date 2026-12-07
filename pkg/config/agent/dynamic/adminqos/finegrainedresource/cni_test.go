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

package finegrainedresource_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

func TestCNIConfigurationApplyConfiguration(t *testing.T) {
	t.Parallel()
	zero, positive, negative := int64(0), int64(20), int64(-1)
	for _, tc := range []struct {
		name string
		fine *configapi.FineGrainedResourceConfig
		want int64
	}{
		{"missing fine grained config", nil, 15},
		{"missing CNI config", &configapi.FineGrainedResourceConfig{}, 15},
		{"missing reservation", &configapi.FineGrainedResourceConfig{CNIConfig: &configapi.CNIConfig{}}, 15},
		{"zero", &configapi.FineGrainedResourceConfig{CNIConfig: &configapi.CNIConfig{ReservedUnderlayIPs: &zero}}, 0},
		{"positive", &configapi.FineGrainedResourceConfig{CNIConfig: &configapi.CNIConfig{ReservedUnderlayIPs: &positive}}, 20},
		{"negative preserves baseline", &configapi.FineGrainedResourceConfig{CNIConfig: &configapi.CNIConfig{ReservedUnderlayIPs: &negative}}, 15},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conf := dynamic.NewConfiguration()
			conf.CNIConfiguration.ReservedUnderlayIPs = 15
			conf.ApplyConfiguration(&crd.DynamicConfigCRD{
				AdminQoSConfiguration: &configapi.AdminQoSConfiguration{
					Spec: configapi.AdminQoSConfigurationSpec{
						Config: configapi.AdminQoSConfig{FineGrainedResourceConfig: tc.fine},
					},
				},
			})
			require.Equal(t, tc.want, conf.CNIConfiguration.ReservedUnderlayIPs)
		})
	}

	conf := dynamic.NewConfiguration()
	conf.CNIConfiguration.ReservedUnderlayIPs = 15
	conf.ApplyConfiguration(&crd.DynamicConfigCRD{})
	require.Equal(t, int64(15), conf.CNIConfiguration.ReservedUnderlayIPs)
}

func TestCNIConfigurationOverrideRemoval(t *testing.T) {
	t.Parallel()
	baseline := dynamic.NewConfiguration()
	baseline.CNIConfiguration.ReservedUnderlayIPs = 15
	shared := dynamic.NewDynamicAgentConfiguration()
	reserved := int64(20)

	// The shared KCC manager rebuilds each snapshot from its default configuration.
	current := syntax.DeepCopy(baseline).(*dynamic.Configuration)
	current.ApplyConfiguration(&crd.DynamicConfigCRD{
		AdminQoSConfiguration: &configapi.AdminQoSConfiguration{
			Spec: configapi.AdminQoSConfigurationSpec{Config: configapi.AdminQoSConfig{
				FineGrainedResourceConfig: &configapi.FineGrainedResourceConfig{
					CNIConfig: &configapi.CNIConfig{ReservedUnderlayIPs: &reserved},
				},
			}},
		},
	})
	shared.SetDynamicConfiguration(current)
	require.Equal(t, reserved, shared.GetDynamicConfiguration().CNIConfiguration.ReservedUnderlayIPs)

	updated := syntax.DeepCopy(baseline).(*dynamic.Configuration)
	updated.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: &configapi.AdminQoSConfiguration{}})
	shared.SetDynamicConfiguration(updated)
	require.Equal(t, int64(15), shared.GetDynamicConfiguration().CNIConfiguration.ReservedUnderlayIPs)
	require.Equal(t, int64(15), baseline.CNIConfiguration.ReservedUnderlayIPs)
	require.Equal(t, reserved, current.CNIConfiguration.ReservedUnderlayIPs)
}
