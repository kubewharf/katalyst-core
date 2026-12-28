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

package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/process"
)

const summaryCPUAndMemoryQueryKey = "only_cpu_and_memory"

type KubeletSummaryClient struct {
	baseConf   *global.BaseConfiguration
	httpClient *http.Client
	timeout    time.Duration
}

func NewKubeletSummaryClient(baseConf *global.BaseConfiguration, timeout ...time.Duration) *KubeletSummaryClient {
	httpClient := process.NewDefaultHTTPClient()
	if len(timeout) > 0 && timeout[0] > 0 {
		httpClient.Timeout = timeout[0]
	}
	return &KubeletSummaryClient{baseConf: baseConf, httpClient: httpClient, timeout: httpClient.Timeout}
}

func (c *KubeletSummaryClient) Summary(ctx context.Context) (*statsapi.Summary, error) {
	return c.summary(ctx, false)
}

// CPUAndMemorySummary avoids filesystem, volume and log statistics.
func (c *KubeletSummaryClient) CPUAndMemorySummary(ctx context.Context) (*statsapi.Summary, error) {
	return c.summary(ctx, true)
}

func (c *KubeletSummaryClient) summary(ctx context.Context, onlyCPUAndMemory bool) (*statsapi.Summary, error) {
	endpoint, err := url.Parse("/" + strings.TrimLeft(c.baseConf.KubeletSummaryEndpoint, "/"))
	if err != nil {
		return nil, err
	}
	query := endpoint.Query()
	if onlyCPUAndMemory {
		query.Set(summaryCPUAndMemoryQueryKey, "true")
	} else {
		query.Del(summaryCPUAndMemoryQueryKey)
	}
	endpoint.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	summary := &statsapi.Summary{}
	if c.baseConf.KubeletSecurePortEnabled {
		if err := native.GetAndUnmarshalForHttpsWithTimeout(ctx, c.baseConf.KubeletSecurePort, c.baseConf.NodeAddress,
			endpoint.String(), c.baseConf.APIAuthTokenFile, summary, c.timeout); err != nil {
			return nil, fmt.Errorf("failed to get Summary via secure port: %w", err)
		}
	} else {
		uri := fmt.Sprintf("http://localhost:%v%s", c.baseConf.KubeletReadOnlyPort, endpoint.String())
		if err := process.GetAndUnmarshalWithClient(ctx, c.httpClient, uri, summary); err != nil {
			return nil, fmt.Errorf("failed to get Summary: %w", err)
		}
	}
	return summary, nil
}
