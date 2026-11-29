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

package pod

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGetContainerIDMissingEntrySentinels(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		podUID    string
		container string
		wantID    string
		wantError error
	}{
		{name: "missing pod", podUID: "absent", container: "running", wantError: ErrPodNotFound},
		{name: "missing container", podUID: "present", container: "absent", wantError: ErrContainerNotFound},
		{name: "empty container id", podUID: "present", container: "starting", wantError: ErrContainerNotFound},
		{name: "running container", podUID: "present", container: "running", wantID: "container-id"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fetcher := &podFetcherImpl{
				kubeletPodsCache: map[string]*v1.Pod{
					"present": {
						ObjectMeta: metav1.ObjectMeta{UID: "present"},
						Status: v1.PodStatus{ContainerStatuses: []v1.ContainerStatus{
							{Name: "running", ContainerID: "containerd://container-id"},
							{Name: "starting"},
						}},
					},
				},
			}
			id, err := fetcher.GetContainerID(tc.podUID, tc.container)
			require.Equal(t, tc.wantID, id)
			if tc.wantError == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantError)
			require.False(t, errors.Is(err, map[error]error{
				ErrPodNotFound:       ErrContainerNotFound,
				ErrContainerNotFound: ErrPodNotFound,
			}[tc.wantError]), "missing Pod and container errors remain distinct")
		})
	}
}

func TestGetContainerIDNilFetcherIsNotMissingEntry(t *testing.T) {
	t.Parallel()
	var fetcher *podFetcherImpl
	id, err := fetcher.GetContainerID("pod", "container")
	require.Empty(t, id)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrPodNotFound)
	require.NotErrorIs(t, err, ErrContainerNotFound)
}
