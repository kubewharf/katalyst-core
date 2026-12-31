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

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	qrmconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
)

func TestGenericQRMResourceDeclarationAnnotationKey(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"", " example.com/resource-declaration "} {
		key := key
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			options := NewGenericQRMPluginOptions()
			conf := qrmconfig.NewGenericQRMPluginConfiguration()
			require.Empty(t, options.ResourceDeclarationAnnotationKey)
			require.Empty(t, conf.ResourceDeclarationAnnotationKey)
			flags := &cliflag.NamedFlagSets{}
			options.AddFlags(flags)
			require.NoError(t, flags.FlagSet("qrm").Parse([]string{"--resource-declaration-annotation-key=" + key}))
			require.NoError(t, options.ApplyTo(conf))
			if key == "" {
				require.Empty(t, conf.ResourceDeclarationAnnotationKey)
			} else {
				require.Equal(t, "example.com/resource-declaration", conf.ResourceDeclarationAnnotationKey)
			}
		})
	}
}
