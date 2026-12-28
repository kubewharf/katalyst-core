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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/opencontainers/runc/libcontainer/cgroups"

	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

// StatMemoryCgroupWithRelativePath stats the memory cgroup directory for rel.
func StatMemoryCgroupWithRelativePath(rel string) (os.FileInfo, error) {
	return os.Stat(common.GetAbsCgroupPath(common.CgroupSubsysMemory, rel))
}

// WriteMemoryKnobWithRelativePath writes value to file under the memory cgroup
// directory for rel, verifies directory identity across the write, and checks
// readback (tolerating kernel downward page-size rounding for non-negative
// integers and cgroup v1 unlimited readback).
// The caller's bounded worker owns this write until the syscall really returns.
func WriteMemoryKnobWithRelativePath(rel, file, value string) error {
	dir := common.GetAbsCgroupPath(common.CgroupSubsysMemory, rel)
	before, err := os.Stat(dir)
	if err != nil {
		return err
	}
	pageSize := int64(os.Getpagesize())
	if file == common.CgroupMemoryLimitFileV1 && value == "-1" {
		if existing, err := cgroups.ReadFile(dir, file); err == nil && memoryKnobMatchesValue(file, value, strings.TrimSpace(existing), pageSize) {
			after, err := os.Stat(dir)
			if err != nil {
				return err
			}
			if !os.SameFile(before, after) {
				return fmt.Errorf("%w: %s", common.ErrCgroupIdentityChanged, dir)
			}
			return nil
		}
	}
	if err, _, _ := common.InstrumentedWriteFileIfChange(dir, file, value); err != nil {
		return err
	}
	actual, err := cgroups.ReadFile(dir, file)
	if err != nil {
		return err
	}
	after, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) {
		return fmt.Errorf("%w: %s", common.ErrCgroupIdentityChanged, dir)
	}
	actual = strings.TrimSpace(actual)
	if memoryKnobMatchesValue(file, value, actual, pageSize) {
		return nil
	}
	return fmt.Errorf("memory knob %s readback %q does not match %q", filepath.Join(dir, file), actual, value)
}

func memoryKnobMatchesValue(file, wantRaw, gotRaw string, pageSize int64) bool {
	if gotRaw == wantRaw {
		return true
	}
	want, wantErr := strconv.ParseInt(wantRaw, 10, 64)
	got, gotErr := strconv.ParseInt(gotRaw, 10, 64)
	if wantErr != nil || gotErr != nil || pageSize <= 0 {
		return false
	}
	// The kernel rounds byte limits down to its page size.
	if want >= 0 && got == want/pageSize*pageSize {
		return true
	}
	// In cgroup v1, writing "-1" to memory.limit_in_bytes sets PAGE_COUNTER_MAX,
	// which reads back as page-aligned math.MaxInt64 (or math.MaxInt64).
	if file == common.CgroupMemoryLimitFileV1 && want == -1 && got >= math.MaxInt64/pageSize*pageSize {
		return true
	}
	return false
}
