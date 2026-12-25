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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	configv1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

func TestCgroupMemoryLimitConfigurationDefaultsAndApply(t *testing.T) {
	t.Parallel()
	cfg := NewCgroupMemoryLimitConfiguration()
	require.False(t, cfg.Enable)
	require.Nil(t, cfg.Entries)

	// Nil CRD fields keep defaults untouched.
	cfg.ApplyConfiguration(&crd.DynamicConfigCRD{})
	require.False(t, cfg.Enable)
	require.Nil(t, cfg.Entries)

	enabled := true
	behavior := configv1alpha1.CgroupMemoryLimitDisableReset
	reserved := resource.MustParse("120Gi")
	reservedRatio := 0.08
	highMargin := resource.MustParse("32Gi")
	raw := &configv1alpha1.CgroupMemoryLimitConfig{
		Enable: &enabled,
		Entries: []configv1alpha1.CgroupMemoryLimitEntry{
			{
				CgroupPath:          "workloads/",
				DisableBehavior:     &behavior,
				ReservedMemory:      &reserved,
				ReservedMemoryRatio: &reservedRatio,
				MemoryHighMargin:    &highMargin,
			},
		},
	}
	aqc := &configv1alpha1.AdminQoSConfiguration{}
	aqc.Spec.Config.AdvisorConfig = &configv1alpha1.AdvisorConfig{
		MemoryAdvisorConfig: &configv1alpha1.MemoryAdvisorConfig{
			CgroupMemoryLimitConfig: raw,
		},
	}
	cfg.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: aqc})
	require.True(t, cfg.Enable)
	require.Len(t, cfg.Entries, 1)
	require.Equal(t, "/workloads", cfg.Entries[0].CgroupPath)
	require.Equal(t, configv1alpha1.CgroupMemoryLimitDisableReset, cfg.Entries[0].DisableBehavior)
	require.Equal(t, reserved.Value(), *cfg.Entries[0].ReservedMemory)
	require.Equal(t, reservedRatio, *cfg.Entries[0].ReservedMemoryRatio)
	require.Equal(t, highMargin.Value(), *cfg.Entries[0].MemoryHighMargin)

	// Mutating source CRD does not affect applied config.
	*raw.Enable = false
	raw.Entries[0].ReservedMemory.Set(1)
	*raw.Entries[0].ReservedMemoryRatio = 0.5
	require.True(t, cfg.Enable)
	require.Equal(t, int64(120<<30), *cfg.Entries[0].ReservedMemory)
	require.Equal(t, 0.08, *cfg.Entries[0].ReservedMemoryRatio)

	// Invalid dynamic config is ignored and keeps previous valid state.
	badBehavior := configv1alpha1.CgroupMemoryLimitDisableBehavior("drop")
	aqc.Spec.Config.AdvisorConfig.MemoryAdvisorConfig.CgroupMemoryLimitConfig = &configv1alpha1.CgroupMemoryLimitConfig{
		Enable: &enabled,
		Entries: []configv1alpha1.CgroupMemoryLimitEntry{
			{CgroupPath: "/workloads", DisableBehavior: &badBehavior, ReservedMemory: &reserved},
		},
	}
	cfg.ApplyConfiguration(&crd.DynamicConfigCRD{AdminQoSConfiguration: aqc})
	require.True(t, cfg.Enable)
	require.Len(t, cfg.Entries, 1)
	require.Equal(t, configv1alpha1.CgroupMemoryLimitDisableReset, cfg.Entries[0].DisableBehavior)
}

func TestConvertCgroupMemoryLimitConfigValidation(t *testing.T) {
	t.Parallel()
	enabled := true
	disabled := false
	reserved := resource.MustParse("10Gi")
	neg := resource.MustParse("-1Gi")
	overRatio := 1.2
	negRatio := -0.1

	cases := []struct {
		name    string
		raw     *configv1alpha1.CgroupMemoryLimitConfig
		wantErr string
	}{
		{
			name:    "root path rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/", ReservedMemory: &reserved}}},
			wantErr: "root cgroup",
		},
		{
			name:    "traversal rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/a/../b", ReservedMemory: &reserved}}},
			wantErr: "..",
		},
		{
			name:    "kubepods rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/kubepods", ReservedMemory: &reserved}}},
			wantErr: "/kubepods",
		},
		{
			name:    "kubepods child rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/kubepods/burstable", ReservedMemory: &reserved}}},
			wantErr: "/kubepods",
		},
		{
			name: "duplicate paths rejected",
			raw: &configv1alpha1.CgroupMemoryLimitConfig{
				Enable: &enabled,
				Entries: []configv1alpha1.CgroupMemoryLimitEntry{
					{CgroupPath: "/workloads", ReservedMemory: &reserved},
					{CgroupPath: "workloads/", ReservedMemory: &reserved},
				},
			},
			wantErr: "overlaps",
		},
		{
			name: "overlapping ancestor/descendant rejected",
			raw: &configv1alpha1.CgroupMemoryLimitConfig{
				Enable: &enabled,
				Entries: []configv1alpha1.CgroupMemoryLimitEntry{
					{CgroupPath: "/workloads", ReservedMemory: &reserved},
					{CgroupPath: "/workloads/team-a", ReservedMemory: &reserved},
				},
			},
			wantErr: "overlaps",
		},
		{
			name:    "ratio above 1 rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/workloads", ReservedMemoryRatio: &overRatio}}},
			wantErr: "within [0, 1]",
		},
		{
			name:    "ratio below 0 rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/workloads", MemoryHighRatio: &negRatio}}},
			wantErr: "within [0, 1]",
		},
		{
			name:    "negative quantity rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/workloads", ReservedMemory: &neg}}},
			wantErr: "between 0 and",
		},
		{
			name:    "enabled entry without upper bound rejected",
			raw:     &configv1alpha1.CgroupMemoryLimitConfig{Enable: &enabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/workloads"}}},
			wantErr: "must specify at least one",
		},
		{
			name: "disabled entry without upper bound allowed",
			raw:  &configv1alpha1.CgroupMemoryLimitConfig{Enable: &disabled, Entries: []configv1alpha1.CgroupMemoryLimitEntry{{CgroupPath: "/workloads"}}},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ConvertCgroupMemoryLimitConfig(tc.raw)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, configv1alpha1.CgroupMemoryLimitDisableKeep, got.Entries[0].DisableBehavior)
		})
	}
}

func TestLoadCgroupMemoryLimitConfigFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"enable":true,"entries":[{"cgroupPath":"/workloads","reservedMemory":"16Gi"}]}`), 0o600))

	raw, err := LoadCgroupMemoryLimitConfigFile(path)
	require.NoError(t, err)
	require.NotNil(t, raw.Enable)
	require.True(t, *raw.Enable)
	require.Len(t, raw.Entries, 1)
	require.Equal(t, "/workloads", raw.Entries[0].CgroupPath)

	_, err = LoadCgroupMemoryLimitConfigFile(filepath.Join(dir, "missing.json"))
	require.Error(t, err)

	badPath := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(badPath, []byte(`{not-json`), 0o600))
	_, err = LoadCgroupMemoryLimitConfigFile(badPath)
	require.Error(t, err)
}
