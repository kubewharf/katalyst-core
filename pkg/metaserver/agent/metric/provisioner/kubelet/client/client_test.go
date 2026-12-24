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

package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
)

func TestCPUAndMemorySummaryPreservesQuery(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.RequestURI
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{KubeletConfiguration: &global.KubeletConfiguration{
		KubeletReadOnlyPort:    server.Listener.Addr().(*net.TCPAddr).Port,
		KubeletSummaryEndpoint: "//stats/summary?custom=value&only_cpu_and_memory=false",
	}}
	c := NewKubeletSummaryClient(base)
	_, err := c.CPUAndMemorySummary(context.Background())
	require.NoError(t, err)
	require.Equal(t, "/stats/summary?custom=value&only_cpu_and_memory=true", <-requests)
	_, err = c.Summary(context.Background())
	require.NoError(t, err)
	require.Equal(t, "/stats/summary?custom=value", <-requests)
}

func TestSummaryTimeoutAndCancellation(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	base := &global.BaseConfiguration{KubeletConfiguration: &global.KubeletConfiguration{
		KubeletReadOnlyPort:    server.Listener.Addr().(*net.TCPAddr).Port,
		KubeletSummaryEndpoint: "/stats/summary",
	}}
	c := NewKubeletSummaryClient(base, 20*time.Millisecond)
	_, err := c.CPUAndMemorySummary(context.Background())
	require.True(t, errors.Is(err, context.DeadlineExceeded))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.Summary(ctx)
	require.True(t, errors.Is(err, context.Canceled))
}

func TestSummaryNormalizesEndpoint(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.RequestURI
		fmt.Fprint(w, `{ "node": { "nodeName": "test-node" } }`)
	}))
	defer server.Close()
	base := &global.BaseConfiguration{KubeletConfiguration: &global.KubeletConfiguration{
		KubeletReadOnlyPort:    server.Listener.Addr().(*net.TCPAddr).Port,
		KubeletSummaryEndpoint: "/stats/summary",
	}}
	summary, err := NewKubeletSummaryClient(base).Summary(context.Background())
	require.NoError(t, err)
	require.Equal(t, "test-node", summary.Node.NodeName)
	require.Equal(t, "/stats/summary", <-requests)
}
