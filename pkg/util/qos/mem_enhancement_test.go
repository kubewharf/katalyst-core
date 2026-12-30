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

package qos

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestGetActualNUMABindingResultSet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		result  *string
		binding bool
		want    machine.CPUSet
		wantErr bool
	}{
		{name: "missing unbound result", want: machine.NewCPUSet()},
		{name: "missing requested binding", binding: true, wantErr: true},
		{name: "unbound sentinel", result: stringPointer("-1"), want: machine.NewCPUSet()},
		{name: "sentinel on binding request", result: stringPointer("-1"), binding: true, wantErr: true},
		{name: "single NUMA", result: stringPointer("0"), want: machine.NewCPUSet(0)},
		{name: "multiple NUMAs", result: stringPointer("2,0,2"), want: machine.NewCPUSet(0, 2)},
		{name: "empty result", result: stringPointer(""), wantErr: true},
		{name: "range unsupported", result: stringPointer("0-2"), wantErr: true},
		{name: "negative ID", result: stringPointer("0,-1"), wantErr: true},
		{name: "empty token", result: stringPointer("0,"), wantErr: true},
		{name: "invalid token", result: stringPointer("0,x"), wantErr: true},
		{name: "overflow", result: stringPointer("999999999999999999999999"), wantErr: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			if tc.result != nil {
				p.Annotations[apiconsts.PodAnnotationNUMABindResultKey] = *tc.result
			}
			if tc.binding {
				p.Annotations[apiconsts.PodAnnotationMemoryEnhancementKey] = `{"numa_binding":"true"}`
			}
			got, err := GetActualNUMABindingResultSet(generic.NewQoSConfiguration(), p)
			if tc.wantErr {
				require.Error(t, err)
				require.True(t, got.IsEmpty(), "invalid input must not return a partial binding")
				return
			}
			require.NoError(t, err)
			require.True(t, tc.want.Equals(got), "want %s, got %s", tc.want.String(), got.String())
		})
	}
	_, err := GetActualNUMABindingResultSet(generic.NewQoSConfiguration(), nil)
	require.Error(t, err)
}

func stringPointer(value string) *string { return &value }
