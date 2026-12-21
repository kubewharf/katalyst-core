//go:build linux
// +build linux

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

package manager

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

func TestMemoryKnobWithRelativePath(t *testing.T) {
	t.Parallel()
	mu.Lock()
	t.Cleanup(mu.Unlock)

	root := t.TempDir()
	origMount := common.CgroupFSMountPoint
	common.CgroupFSMountPoint = root
	t.Cleanup(func() { common.CgroupFSMountPoint = origMount })

	undo := common.SetCgroup2UnifiedModeOverride(true)
	t.Cleanup(undo)

	rel := "/test-pod"
	dir := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	info, err := StatMemoryCgroupWithRelativePath(rel)
	require.NoError(t, err)
	require.True(t, info.IsDir())

	knobFile := filepath.Join(dir, common.CgroupMemoryLimitFileV2)
	require.NoError(t, os.WriteFile(knobFile, []byte("max\n"), 0o644))

	// Exact write and readback.
	require.NoError(t, WriteMemoryKnobWithRelativePath(rel, common.CgroupMemoryLimitFileV2, "8192"))
	got, err := os.ReadFile(knobFile)
	require.NoError(t, err)
	require.Equal(t, "8192", string(got))

	// No-op when trimmed value already matches.
	pageSize := int64(os.Getpagesize())
	rounded := strconv.FormatInt(2*pageSize, 10)
	require.NoError(t, os.WriteFile(knobFile, []byte(rounded+"\n"), 0o644))
	require.NoError(t, WriteMemoryKnobWithRelativePath(rel, common.CgroupMemoryLimitFileV2, rounded))

	// Write "max" succeeds and reads back "max".
	require.NoError(t, WriteMemoryKnobWithRelativePath(rel, common.CgroupMemoryLimitFileV2, "max"))
	got, err = os.ReadFile(knobFile)
	require.NoError(t, err)
	require.Equal(t, "max", string(got))

	// Missing directory returns error.
	_, err = StatMemoryCgroupWithRelativePath("/missing")
	require.Error(t, err)
	require.Error(t, WriteMemoryKnobWithRelativePath("/missing", common.CgroupMemoryLimitFileV2, "4096"))
}
