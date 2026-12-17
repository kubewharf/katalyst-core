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

package accompanyresource

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestAllocateAffinityDevices(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		candidates []string
		selected   []string
		requested  int
		expected   []string
	}{
		{
			name:       "preserves shared-first candidate order",
			candidates: []string{"r1", "r0"},
			requested:  1,
			expected:   []string{"r1"},
		},
		{
			name:       "skips unrelated candidates",
			candidates: []string{"r2", "r0", "r1"},
			requested:  1,
			expected:   []string{"r0"},
		},
		{
			name:       "does not substitute an unmapped device",
			candidates: []string{"r2"},
			requested:  1,
			expected:   []string{},
		},
		{
			name:       "reusable selection counts toward demand",
			candidates: []string{"r1", "r0"},
			selected:   []string{"r2"},
			requested:  2,
			expected:   []string{"r1", "r2"},
		},
		{
			name:       "deduplicates candidates",
			candidates: []string{"r1", "r1", "r0"},
			requested:  2,
			expected:   []string{"r0", "r1"},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := &allocate.AllocationContext{
				ResourceReq:           &v1alpha1.ResourceRequest{},
				ResourceName:          "rdma",
				AccompanyResourceName: "gpu",
				Emitter:               metrics.DummyMetrics{},
			}
			result, err := NewAccompanyResourceStrategy().allocateAffinityDevices(
				ctx,
				[]string{"g0", "g1"},
				map[string]map[string]machine.DeviceIDs{
					"g0": {"pcie": {"r1"}},
					"g1": {"pcie": {"r0"}},
				},
				[]string{"pcie"},
				tt.candidates,
				sets.NewString(tt.selected...),
				tt.requested,
				"gpu",
			)
			require.NoError(t, err)
			require.True(t, result.Success)
			require.Equal(t, tt.expected, result.AllocatedDevices)
		})
	}
}
