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

package metaserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"

	metaconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
)

func TestKubeletMemoryCollectionHasNoIndependentFlag(t *testing.T) {
	t.Parallel()
	o := NewMetricFetcherOptions()
	fss := &cliflag.NamedFlagSets{}
	o.AddFlags(fss)
	require.Nil(t, fss.FlagSet("metric-server").Lookup("metric-kubelet-memory-pressure-enabled"))
	require.Nil(t, fss.FlagSet("metric-server").Lookup("kubelet-memory-collect-interval"))
	c := &metaconfig.MetricConfiguration{KubeletMetricConfiguration: &metaconfig.KubeletMetricConfiguration{}, RodanMetricConfiguration: &metaconfig.RodanMetricConfiguration{}}
	require.NoError(t, o.ApplyTo(c))
	require.Contains(t, c.MetricProvisions, metaconfig.MetricProvisionerKubelet)
	require.NotContains(t, c.ProvisionerIntervals, metaconfig.MetricProvisionerKubelet)
	require.Equal(t, 5*time.Second, c.DefaultInterval)
	require.True(t, c.KubeletSummaryFull)
	require.Equal(t, 10*time.Second, c.KubeletSummaryTimeout)
	require.NoError(t, fss.FlagSet("metric-server").Parse([]string{"--metric-provisioner-intervals=kubelet=30", "--kubelet-summary-full=false"}))
	require.NoError(t, o.ApplyTo(c))
	require.Equal(t, 30*time.Second, c.ProvisionerIntervals[metaconfig.MetricProvisionerKubelet])
	require.False(t, c.KubeletSummaryFull)
	o.KubeletOptions.SummaryTimeout = 0
	require.Error(t, o.ApplyTo(c))
}
