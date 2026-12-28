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

package memory

import (
	"math"
	"time"

	staticconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
)

func pressureTrendBounds(cfg staticconfig.SystemPressureTrendConfiguration, horizon, originalMaxAge time.Duration) pressureTrendConfig {
	maxAge := cfg.MaxAge
	if originalMaxAge < maxAge {
		maxAge = originalMaxAge
	}
	return pressureTrendConfig{
		horizon: horizon, maxAge: maxAge, maxGap: cfg.MaxGap, window: cfg.Window,
		minRate: float64(cfg.MinRateBytesPerSecond), maxBytes: float64(cfg.MaxBytes), maxCapacityFraction: cfg.MaxCapacityFraction,
	}
}

// Both the original detector and the predictor use this calculation on the
// same meminfo read. A missing reclaimable field is not an observed zero.
func systemWatermarkAvailable(sample systemWatermarkSample, factor float64) (float64, bool) {
	available := float64(sample.freeBytes)
	if factor > 0 {
		if sample.inactiveFileBytes == nil || sample.slabReclaimableBytes == nil ||
			*sample.inactiveFileBytes > math.MaxUint64-*sample.slabReclaimableBytes {
			return 0, false
		}
		available += factor * float64(*sample.inactiveFileBytes+*sample.slabReclaimableBytes)
	}
	return available, true
}
