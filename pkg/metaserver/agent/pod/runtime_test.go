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

package pod

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	critesting "k8s.io/cri-api/pkg/apis/testing"
	"k8s.io/kubernetes/pkg/kubelet/types"
)

// Runtime cgroup handlers can implement the inventory interface without exposing
// CRI queries used internally by podFetcherImpl.
var _ RuntimePodFetcher = (interface {
	GetPods(bool) ([]*RuntimePod, error)
	GetContainerInfo(string) (map[string]string, error)
})(nil)

type filteredRuntimeService struct {
	*critesting.FakeRuntimeService
	filter     *runtimeapi.ContainerFilter
	containers []*runtimeapi.Container
	err        error
	calls      int
}

func (s *filteredRuntimeService) ListContainers(filter *runtimeapi.ContainerFilter) ([]*runtimeapi.Container, error) {
	s.filter = filter
	s.calls++
	return s.containers, s.err
}

func TestContainerRunningUsesNarrowRuntimeQuery(t *testing.T) {
	t.Parallel()

	container := &runtimeapi.Container{
		Id: "exact-id", Metadata: &runtimeapi.ContainerMetadata{Name: "main"},
		State: runtimeapi.ContainerState_CONTAINER_RUNNING, Labels: map[string]string{types.KubernetesPodUIDLabel: "pod"},
	}
	service := &filteredRuntimeService{FakeRuntimeService: critesting.NewFakeRuntimeService(), containers: []*runtimeapi.Container{container}}
	fetcher := &podFetcherImpl{runtimePodFetcher: &runtimePodFetcherImpl{runtimeService: service}}
	running, err := fetcher.IsContainerRunningInRuntime(context.Background(), "pod", "main", "exact-id")
	require.NoError(t, err)
	require.True(t, running)
	require.Equal(t, 1, service.calls)
	require.Empty(t, service.GetCalls(), "single-container lookup must not enumerate sandboxes")
	require.NotNil(t, service.filter)
	require.Equal(t, "exact-id", service.filter.Id)
	require.NotNil(t, service.filter.State)
	require.Equal(t, runtimeapi.ContainerState_CONTAINER_RUNNING, service.filter.State.State)
	require.Equal(t, map[string]string{types.KubernetesPodUIDLabel: "pod"}, service.filter.LabelSelector)
}

func TestContainerRunningRejectsMismatchedRuntimeResults(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"id", "pod", "name", "state", "metadata", "missing", "rpc-error", "canceled"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c := &runtimeapi.Container{
				Id: "exact-id", Metadata: &runtimeapi.ContainerMetadata{Name: "main"},
				State: runtimeapi.ContainerState_CONTAINER_RUNNING, Labels: map[string]string{types.KubernetesPodUIDLabel: "pod"},
			}
			s := &filteredRuntimeService{FakeRuntimeService: critesting.NewFakeRuntimeService(), containers: []*runtimeapi.Container{c}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sentinel := errors.New("runtime failed")
			switch kind {
			case "id":
				c.Id = "replacement"
			case "pod":
				c.Labels[types.KubernetesPodUIDLabel] = "other"
			case "name":
				c.Metadata.Name = "other"
			case "state":
				c.State = runtimeapi.ContainerState_CONTAINER_EXITED
			case "metadata":
				c.Metadata = nil
			case "missing":
				s.containers = nil
			case "rpc-error":
				s.err = sentinel // valid-looking result plus error must not leak true
			case "canceled":
				cancel()
			}
			fetcher := &podFetcherImpl{runtimePodFetcher: &runtimePodFetcherImpl{runtimeService: s}}
			got, err := fetcher.IsContainerRunningInRuntime(ctx, "pod", "main", "exact-id")
			require.False(t, got)
			if kind == "rpc-error" {
				require.ErrorIs(t, err, sentinel)
			} else if kind == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, s.calls)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRuntimeInventoryStillIncludesSandboxesAndAllRunningContainers(t *testing.T) {
	t.Parallel()

	service := critesting.NewFakeRuntimeService()
	for _, id := range []string{"ready-first", "ready-second"} {
		service.Sandboxes[id] = &critesting.FakePodSandbox{PodSandboxStatus: runtimeapi.PodSandboxStatus{
			Id: id, Metadata: &runtimeapi.PodSandboxMetadata{Uid: "pod", Name: "pod-name", Namespace: "namespace"},
			State: runtimeapi.PodSandboxState_SANDBOX_READY,
		}}
	}
	for _, id := range []string{"first", "second"} {
		service.Containers[id] = &critesting.FakeContainer{ContainerStatus: runtimeapi.ContainerStatus{
			Id: id, Metadata: &runtimeapi.ContainerMetadata{Name: id}, State: runtimeapi.ContainerState_CONTAINER_RUNNING,
			Labels: map[string]string{types.KubernetesPodUIDLabel: "pod"},
		}}
	}
	fetcher := &runtimePodFetcherImpl{runtimeService: service}
	pods, err := fetcher.GetPods(false)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	require.Len(t, pods[0].Containers, 2)
	require.EqualValues(t, "pod", pods[0].UID)
	require.Equal(t, "pod-name", pods[0].Name)
	require.Equal(t, "namespace", pods[0].Namespace)
	require.Len(t, pods[0].Sandboxes, 2)
	require.ElementsMatch(t, []string{"ready-first", "ready-second"}, []string{pods[0].Sandboxes[0].Id, pods[0].Sandboxes[1].Id})
	require.ElementsMatch(t, []string{"first", "second"}, []string{pods[0].Containers[0].Id, pods[0].Containers[1].Id})
	require.Equal(t, []string{"ListPodSandbox", "ListContainers"}, service.GetCalls())
}

func TestRuntimePodFetcherImpl_GetContainerInfoPreservesGRPCStatus(t *testing.T) {
	t.Parallel()

	fakeRuntimeService := critesting.NewFakeRuntimeService()
	fakeRuntimeService.Errors["ContainerStatus"] = []error{
		status.Error(codes.NotFound, "container not found"),
	}
	fakeRuntimePodFetcher := &runtimePodFetcherImpl{
		runtimeService: fakeRuntimeService,
	}

	resp, err := fakeRuntimePodFetcher.GetContainerInfo("missing-container")

	assert.Nil(t, resp)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestRuntimePodFetcherImpl_GetContainerInfo(t *testing.T) {
	t.Parallel()

	fakeRuntimeService := critesting.NewFakeRuntimeService()

	// Add a fake container to the fake runtime
	fakeRuntimeService.Containers["fakeContainerID"] = &critesting.FakeContainer{
		ContainerStatus: runtimeapi.ContainerStatus{
			Id: "fakeContainerID",
		},
	}

	fakeRuntimePodFetcher := &runtimePodFetcherImpl{
		runtimeService: fakeRuntimeService,
	}

	// Should throw an error because the containerID is invalid
	resp, err := fakeRuntimePodFetcher.GetContainerInfo("invalidContainerID")
	assert.Nil(t, resp)
	assert.Error(t, err)

	// Should throw an error because the containerStatus has no info
	resp, err = fakeRuntimePodFetcher.GetContainerInfo("fakeContainerID")
	assert.Nil(t, resp)
	assert.Error(t, err)
}
