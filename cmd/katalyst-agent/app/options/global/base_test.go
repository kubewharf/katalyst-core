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

package global

import (
	"testing"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	agentglobal "github.com/kubewharf/katalyst-core/pkg/config/agent/global"
)

func TestBaseOptionsDoNotExposeCompatibilityCheckpointDirectory(t *testing.T) {
	t.Parallel()

	options := NewBaseOptions()
	flags := &cliflag.NamedFlagSets{}
	options.AddFlags(flags)
	require.Nil(t, flags.FlagSet("base").Lookup("compatibility-checkpoint-dir"))
	configuration := agentglobal.NewBaseConfiguration()
	require.NoError(t, options.ApplyTo(configuration))
	require.Equal(t, options.RuntimeEndpoint, configuration.RuntimeEndpoint)
}
