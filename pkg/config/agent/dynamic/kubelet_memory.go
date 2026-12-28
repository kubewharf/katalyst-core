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

package dynamic

import evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"

// KubeletConfigRequiredForMemorySnapshot reports whether Pod-domain memory needs
// kubelet configuration metadata from the shared fetcher. Policy interpretation
// stays here; collection only checks whether the metadata is required.
func (c *Configuration) KubeletConfigRequiredForMemorySnapshot() bool {
	if c == nil || !c.EnableSystemLevelEviction {
		return false
	}
	if c.SystemKubeletMemoryReserveOverride != nil {
		if _, err := evictionconfig.KubeletMemoryReserveBytes(*c.SystemKubeletMemoryReserveOverride); err != nil {
			return false
		}
	}
	if c.SystemKubeletMemoryHardThresholdOverride != nil {
		if _, ignored, err := evictionconfig.ParseKubeletMemoryHardThreshold(*c.SystemKubeletMemoryHardThresholdOverride); err != nil || ignored {
			return false
		}
	}
	// Following the actual Pod budget needs no reservation metadata. When the
	// threshold is also overridden, Summary alone supplies the required sample.
	if c.SystemKubeletMemoryReserveOverride == nil && c.SystemKubeletMemoryHardThresholdOverride != nil {
		return false
	}
	for _, policy := range []struct {
		raw      *string
		fallback string
	}{
		{c.SystemEvictionPolicy, evictionconfig.DefaultSystemEvictionPolicy},
		{c.SystemReclaimedEvictionPolicy, evictionconfig.DefaultSystemReclaimedEvictionPolicy},
	} {
		raw := policy.fallback
		if policy.raw != nil {
			raw = *policy.raw
		}
		expr, err := evictionconfig.ParseSystemEvictionPolicy(raw)
		if err != nil {
			continue
		}
		for _, source := range expr.Sources() {
			if source == evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory {
				return true
			}
		}
	}
	return false
}
