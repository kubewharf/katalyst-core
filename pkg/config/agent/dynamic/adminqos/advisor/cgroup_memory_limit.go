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

package advisor

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	configv1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

// CgroupMemoryLimitConfiguration holds the validated runtime configuration for
// the cgroup-memory-limit memory advisor plugin.
type CgroupMemoryLimitConfiguration struct {
	Enable  bool
	Entries []CgroupMemoryLimitEntryConfig
}

// CgroupMemoryLimitEntryConfig is the normalized, validated form of one
// CgroupMemoryLimitEntry rule.
type CgroupMemoryLimitEntryConfig struct {
	CgroupPath             string
	Enable                 *bool
	DisableBehavior        configv1alpha1.CgroupMemoryLimitDisableBehavior
	ReservedMemory         *int64
	ReservedMemoryRatio    *float64
	MemoryMax              *int64
	MemoryMaxRatio         *float64
	MemoryHighMargin       *int64
	MemoryHighRatio        *float64
	MinMemoryMax           *int64
	WorkingSetMargin       *int64
	MaxShrinkBytesPerCycle *int64
}

// EffectiveEnable resolves whether this entry is active under the given global enable flag.
func (e CgroupMemoryLimitEntryConfig) EffectiveEnable(globalEnable bool) bool {
	if e.Enable != nil {
		return *e.Enable
	}
	return globalEnable
}

// NewCgroupMemoryLimitConfiguration returns a disabled default configuration.
func NewCgroupMemoryLimitConfiguration() *CgroupMemoryLimitConfiguration {
	return &CgroupMemoryLimitConfiguration{
		Enable: false,
	}
}

// LoadCgroupMemoryLimitConfigFile reads and parses a JSON file matching
// configv1alpha1.CgroupMemoryLimitConfig.
func LoadCgroupMemoryLimitConfigFile(filePath string) (*configv1alpha1.CgroupMemoryLimitConfig, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read cgroup memory limit config file %q: %w", filePath, err)
	}
	var cfg configv1alpha1.CgroupMemoryLimitConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse cgroup memory limit config file %q: %w", filePath, err)
	}
	return &cfg, nil
}

// ValidateAndNormalizeCgroupPath validates that rawPath is a clean, non-root,
// non-kubepods relative cgroup v2 path and returns its canonical "/..." form.
func ValidateAndNormalizeCgroupPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("cgroupPath must not be empty")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("cgroupPath %q must not contain '..'", rawPath)
		}
	}
	cleaned := path.Clean("/" + trimmed)
	if cleaned == "/" {
		return "", fmt.Errorf("cgroupPath %q must not be the root cgroup '/'", rawPath)
	}
	if cleaned == "/kubepods" || strings.HasPrefix(cleaned, "/kubepods/") {
		return "", fmt.Errorf("cgroupPath %q conflicts with kubelet-managed /kubepods hierarchy", rawPath)
	}
	return cleaned, nil
}

func cgroupPathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

func parseNonNegativeQuantity(name string, q *resource.Quantity) (*int64, error) {
	if q == nil {
		return nil, nil
	}
	if q.Sign() < 0 || q.CmpInt64(math.MaxInt64) > 0 {
		return nil, fmt.Errorf("%s must be between 0 and %d bytes, got %q", name, int64(math.MaxInt64), q.String())
	}
	v := q.Value()
	return &v, nil
}

func parseUnitRatio(name string, r *float64) (*float64, error) {
	if r == nil {
		return nil, nil
	}
	if math.IsNaN(*r) || math.IsInf(*r, 0) || *r < 0 || *r > 1 {
		return nil, fmt.Errorf("%s must be within [0, 1], got %v", name, *r)
	}
	v := *r
	return &v, nil
}

// ConvertCgroupMemoryLimitConfig validates and deep-copies raw API config into
// a normalized CgroupMemoryLimitConfiguration.
func ConvertCgroupMemoryLimitConfig(raw *configv1alpha1.CgroupMemoryLimitConfig) (*CgroupMemoryLimitConfiguration, error) {
	out := NewCgroupMemoryLimitConfiguration()
	if raw == nil {
		return out, nil
	}
	if raw.Enable != nil {
		out.Enable = *raw.Enable
	}
	if len(raw.Entries) == 0 {
		return out, nil
	}

	out.Entries = make([]CgroupMemoryLimitEntryConfig, 0, len(raw.Entries))
	for i := range raw.Entries {
		entry := raw.Entries[i]
		cleaned, err := ValidateAndNormalizeCgroupPath(entry.CgroupPath)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		for j := range out.Entries {
			if cgroupPathsOverlap(out.Entries[j].CgroupPath, cleaned) {
				return nil, fmt.Errorf("entries[%d]: cgroupPath %q overlaps with entries[%d] %q", i, cleaned, j, out.Entries[j].CgroupPath)
			}
		}

		behavior := configv1alpha1.CgroupMemoryLimitDisableKeep
		if entry.DisableBehavior != nil {
			switch *entry.DisableBehavior {
			case configv1alpha1.CgroupMemoryLimitDisableKeep, configv1alpha1.CgroupMemoryLimitDisableReset:
				behavior = *entry.DisableBehavior
			default:
				return nil, fmt.Errorf("entries[%d]: invalid disableBehavior %q, want %q or %q",
					i, *entry.DisableBehavior, configv1alpha1.CgroupMemoryLimitDisableKeep, configv1alpha1.CgroupMemoryLimitDisableReset)
			}
		}

		var enablePtr *bool
		if entry.Enable != nil {
			v := *entry.Enable
			enablePtr = &v
		}

		reservedMem, err := parseNonNegativeQuantity("reservedMemory", entry.ReservedMemory)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		reservedRatio, err := parseUnitRatio("reservedMemoryRatio", entry.ReservedMemoryRatio)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		memMax, err := parseNonNegativeQuantity("memoryMax", entry.MemoryMax)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		memMaxRatio, err := parseUnitRatio("memoryMaxRatio", entry.MemoryMaxRatio)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		highMargin, err := parseNonNegativeQuantity("memoryHighMargin", entry.MemoryHighMargin)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		highRatio, err := parseUnitRatio("memoryHighRatio", entry.MemoryHighRatio)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		minMemMax, err := parseNonNegativeQuantity("minMemoryMax", entry.MinMemoryMax)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		wsMargin, err := parseNonNegativeQuantity("workingSetMargin", entry.WorkingSetMargin)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}
		maxShrink, err := parseNonNegativeQuantity("maxShrinkBytesPerCycle", entry.MaxShrinkBytesPerCycle)
		if err != nil {
			return nil, fmt.Errorf("entries[%d]: %w", i, err)
		}

		normalized := CgroupMemoryLimitEntryConfig{
			CgroupPath:             cleaned,
			Enable:                 enablePtr,
			DisableBehavior:        behavior,
			ReservedMemory:         reservedMem,
			ReservedMemoryRatio:    reservedRatio,
			MemoryMax:              memMax,
			MemoryMaxRatio:         memMaxRatio,
			MemoryHighMargin:       highMargin,
			MemoryHighRatio:        highRatio,
			MinMemoryMax:           minMemMax,
			WorkingSetMargin:       wsMargin,
			MaxShrinkBytesPerCycle: maxShrink,
		}
		hasUpperBound := reservedMem != nil || reservedRatio != nil || memMax != nil || memMaxRatio != nil
		if normalized.EffectiveEnable(out.Enable) && !hasUpperBound {
			return nil, fmt.Errorf("entries[%d]: enabled entry %q must specify at least one of reservedMemory, reservedMemoryRatio, memoryMax, or memoryMaxRatio", i, cleaned)
		}

		out.Entries = append(out.Entries, normalized)
	}
	return out, nil
}

// ApplyConfiguration applies dynamic AQC overrides when present. Invalid AQC
// payloads fail safe (logged and ignored) so other dynamic settings keep working.
func (c *CgroupMemoryLimitConfiguration) ApplyConfiguration(conf *crd.DynamicConfigCRD) {
	if conf == nil || conf.AdminQoSConfiguration == nil ||
		conf.AdminQoSConfiguration.Spec.Config.AdvisorConfig == nil ||
		conf.AdminQoSConfiguration.Spec.Config.AdvisorConfig.MemoryAdvisorConfig == nil ||
		conf.AdminQoSConfiguration.Spec.Config.AdvisorConfig.MemoryAdvisorConfig.CgroupMemoryLimitConfig == nil {
		return
	}
	raw := conf.AdminQoSConfiguration.Spec.Config.AdvisorConfig.MemoryAdvisorConfig.CgroupMemoryLimitConfig
	converted, err := ConvertCgroupMemoryLimitConfig(raw)
	if err != nil {
		general.Errorf("ignore invalid dynamic cgroupMemoryLimitConfig: %v", err)
		return
	}
	*c = *converted
}
