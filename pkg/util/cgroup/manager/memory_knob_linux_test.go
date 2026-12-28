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
	"math"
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

	// Cgroup v1 unlimited ("-1") handling.
	undoV1 := common.SetCgroup2UnifiedModeOverride(false)
	t.Cleanup(undoV1)
	v1Dir := filepath.Join(root, common.CgroupSubsysMemory, rel)
	require.NoError(t, os.MkdirAll(v1Dir, 0o755))
	v1KnobFile := filepath.Join(v1Dir, common.CgroupMemoryLimitFileV1)
	unlimitedReadback := strconv.FormatInt(math.MaxInt64/pageSize*pageSize, 10)
	require.NoError(t, os.WriteFile(v1KnobFile, []byte(unlimitedReadback+"\n"), 0o644))
	// Already unlimited: fast-path returns nil without overwriting the file.
	require.NoError(t, WriteMemoryKnobWithRelativePath(rel, common.CgroupMemoryLimitFileV1, "-1"))
	got, err = os.ReadFile(v1KnobFile)
	require.NoError(t, err)
	require.Equal(t, unlimitedReadback+"\n", string(got))

	// Transitioning from finite limit to "-1" writes "-1" and succeeds.
	require.NoError(t, os.WriteFile(v1KnobFile, []byte("8192\n"), 0o644))
	require.NoError(t, WriteMemoryKnobWithRelativePath(rel, common.CgroupMemoryLimitFileV1, "-1"))
	got, err = os.ReadFile(v1KnobFile)
	require.NoError(t, err)
	require.Equal(t, "-1", string(got))
}

func TestMemoryKnobMatchesValue(t *testing.T) {
	t.Parallel()
	const pageSize int64 = 4096
	pageAlignedMax := strconv.FormatInt(math.MaxInt64/pageSize*pageSize, 10)
	maxInt64 := strconv.FormatInt(math.MaxInt64, 10)

	for _, tc := range []struct {
		name     string
		file     string
		want     string
		got      string
		pageSize int64
		match    bool
	}{
		{name: "exact match", file: common.CgroupMemoryLimitFileV1, want: "8192", got: "8192", pageSize: pageSize, match: true},
		{name: "page size downward rounding", file: common.CgroupMemoryLimitFileV1, want: "8193", got: "8192", pageSize: pageSize, match: true},
		{name: "v1 unlimited exact", file: common.CgroupMemoryLimitFileV1, want: "-1", got: "-1", pageSize: pageSize, match: true},
		{name: "v1 unlimited page-aligned max", file: common.CgroupMemoryLimitFileV1, want: "-1", got: pageAlignedMax, pageSize: pageSize, match: true},
		{name: "v1 unlimited maxInt64", file: common.CgroupMemoryLimitFileV1, want: "-1", got: maxInt64, pageSize: pageSize, match: true},
		{name: "v1 unlimited rejects finite", file: common.CgroupMemoryLimitFileV1, want: "-1", got: "8192", pageSize: pageSize, match: false},
		{name: "v1 unlimited rejects zero", file: common.CgroupMemoryLimitFileV1, want: "-1", got: "0", pageSize: pageSize, match: false},
		{name: "v2 max rejects v1 page-aligned max for -1", file: common.CgroupMemoryLimitFileV2, want: "-1", got: pageAlignedMax, pageSize: pageSize, match: false},
		{name: "non-matching value", file: common.CgroupMemoryLimitFileV2, want: "8192", got: "4096", pageSize: pageSize, match: false},
		{name: "invalid page size", file: common.CgroupMemoryLimitFileV1, want: "-1", got: pageAlignedMax, pageSize: 0, match: false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.match, memoryKnobMatchesValue(tc.file, tc.want, tc.got, tc.pageSize))
		})
	}
}
