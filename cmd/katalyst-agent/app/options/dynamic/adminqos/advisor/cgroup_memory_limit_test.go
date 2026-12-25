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
	cliflag "k8s.io/component-base/cli/flag"

	configv1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	advisorconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/advisor"
)

func TestCgroupMemoryLimitOptionsFlags(t *testing.T) {
	t.Parallel()
	fss := cliflag.NamedFlagSets{}
	opts := NewCgroupMemoryLimitOptions()
	opts.AddFlags(&fss)
	fs := fss.FlagSet("cgroup-memory-limit")
	require.NotNil(t, fs.Lookup("cgroup-memory-limit-enable"))
	require.NotNil(t, fs.Lookup("cgroup-memory-limit-config-file"))
	require.Nil(t, fs.Lookup("cgroup-memory-limit-config"), "inline JSON flag must not be exposed")
}

func TestCgroupMemoryLimitOptionsApplyTo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Empty config file uses flag enable switch.
	cfg := advisorconfig.NewCgroupMemoryLimitConfiguration()
	opts := NewCgroupMemoryLimitOptions()
	opts.Enable = true
	require.NoError(t, opts.ApplyTo(cfg))
	require.True(t, cfg.Enable)
	require.Nil(t, cfg.Entries)

	// File omitting "enable" inherits --cgroup-memory-limit-enable.
	inheritPath := filepath.Join(dir, "inherit.json")
	require.NoError(t, os.WriteFile(inheritPath, []byte(`{"entries":[{"cgroupPath":"/workloads","reservedMemory":"32Gi","memoryHighMargin":"8Gi"}]}`), 0o600))
	cfg = advisorconfig.NewCgroupMemoryLimitConfiguration()
	opts = NewCgroupMemoryLimitOptions()
	opts.Enable = true
	opts.ConfigFile = inheritPath
	require.NoError(t, opts.ApplyTo(cfg))
	require.True(t, cfg.Enable)
	require.Len(t, cfg.Entries, 1)
	require.Equal(t, "/workloads", cfg.Entries[0].CgroupPath)
	require.Equal(t, int64(32<<30), *cfg.Entries[0].ReservedMemory)
	require.Equal(t, int64(8<<30), *cfg.Entries[0].MemoryHighMargin)
	require.Equal(t, configv1alpha1.CgroupMemoryLimitDisableKeep, cfg.Entries[0].DisableBehavior)

	// File explicitly setting "enable": false overrides flag.
	explicitOffPath := filepath.Join(dir, "off.json")
	require.NoError(t, os.WriteFile(explicitOffPath, []byte(`{"enable":false,"entries":[{"cgroupPath":"/workloads"}]}`), 0o600))
	cfg = advisorconfig.NewCgroupMemoryLimitConfiguration()
	opts = NewCgroupMemoryLimitOptions()
	opts.Enable = true
	opts.ConfigFile = explicitOffPath
	require.NoError(t, opts.ApplyTo(cfg))
	require.False(t, cfg.Enable)
	require.Len(t, cfg.Entries, 1)

	// Invalid file fails fast.
	invalidPath := filepath.Join(dir, "invalid.json")
	require.NoError(t, os.WriteFile(invalidPath, []byte(`{"enable":true,"entries":[{"cgroupPath":"/kubepods","reservedMemory":"32Gi"}]}`), 0o600))
	opts = NewCgroupMemoryLimitOptions()
	opts.ConfigFile = invalidPath
	require.ErrorContains(t, opts.ApplyTo(advisorconfig.NewCgroupMemoryLimitConfiguration()), "/kubepods")
}
