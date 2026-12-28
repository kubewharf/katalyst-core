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

package eviction

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	evictionapi "k8s.io/kubernetes/pkg/kubelet/eviction/api"
)

// KubeletMemoryReserveBytes Validate before Value: Quantity can represent values beyond signed byte counts.
func KubeletMemoryReserveBytes(q resource.Quantity) (int64, error) {
	max := resource.NewQuantity(math.MaxInt64, resource.DecimalSI)
	if q.Sign() < 0 || q.Cmp(*max) > 0 {
		return 0, fmt.Errorf("kubelet memory reserve must be non-negative and fit int64 bytes")
	}
	return q.Value(), nil
}

// ParseKubeletMemoryHardThreshold Match kubelet's threshold syntax and literal ignored values. Keep percentages
// unconverted until the target Pod-domain capacity is known.
func ParseKubeletMemoryHardThreshold(raw string) (evictionapi.ThresholdValue, bool, error) {
	if strings.HasSuffix(raw, "%") {
		if raw == "0%" || raw == "100%" {
			return evictionapi.ThresholdValue{}, true, nil
		}
		value, err := strconv.ParseFloat(strings.TrimRight(raw, "%"), 32)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 100 {
			return evictionapi.ThresholdValue{}, false, fmt.Errorf("invalid kubelet memory percentage %q", raw)
		}
		return evictionapi.ThresholdValue{Percentage: float32(value) / 100}, false, nil
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil || q.Sign() <= 0 || q.Cmp(*resource.NewQuantity(math.MaxInt64, resource.DecimalSI)) > 0 {
		return evictionapi.ThresholdValue{}, false, fmt.Errorf("kubelet memory hard threshold must be positive and fit int64 bytes: %q", raw)
	}
	return evictionapi.ThresholdValue{Quantity: &q}, false, nil
}
