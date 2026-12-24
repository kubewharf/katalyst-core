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

package kubelet

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

const (
	metricsNameKubeletSummaryRequestDuration = "kubelet_summary_request_duration_seconds"
	metricsNameKubeletSummaryRequestCount    = "kubelet_summary_request_count"
	metricsTagKeyMode                        = "mode"
	metricsTagKeyErrorClass                  = "error_class"
	summaryModeFull                          = "full"
	summaryModeCPUAndMemory                  = "cpu_and_memory"
	collectionErrorClassNone                 = "none"
	collectionErrorClassTimeout              = "timeout"
	collectionErrorClassCanceled             = "canceled"
	collectionErrorClassRequest              = "request"
	collectionErrorClassInvalid              = "invalid"
)

// CollectionErrorClass has bounded cardinality; never use the error text as a tag.
func CollectionErrorClass(err error) string {
	if err == nil {
		return collectionErrorClassNone
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return collectionErrorClassTimeout
	}
	if errors.Is(err, context.Canceled) {
		return collectionErrorClassCanceled
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return collectionErrorClassTimeout
	}
	return collectionErrorClassRequest
}

func (p *KubeletSummaryProvisioner) emitSummaryRequest(mode string, start time.Time, err error) {
	tags := []metrics.MetricTag{{Key: metricsTagKeyMode, Val: mode}}
	_ = p.emitter.StoreFloat64(metricsNameKubeletSummaryRequestDuration, time.Since(start).Seconds(), metrics.MetricTypeNameRaw, tags...)
	_ = p.emitter.StoreInt64(metricsNameKubeletSummaryRequestCount, 1, metrics.MetricTypeNameCount,
		append(tags, metrics.MetricTag{Key: metricsTagKeyErrorClass, Val: CollectionErrorClass(err)})...)
}
