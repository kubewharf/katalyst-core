//go:build linux
// +build linux

/*
Copyright 2022 The Katalyst Authors.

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

package dynamicpolicy

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/opencontainers/runc/libcontainer/cgroups"

	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

func statAdvisorMemoryCgroup(rel string) (os.FileInfo, error) {
	return os.Stat(common.GetAbsCgroupPath(common.CgroupSubsysMemory, rel))
}

// The caller's bounded worker owns this write until the syscall really returns.
func writeAdvisorMemoryKnob(rel, file, value string) error {
	dir := common.GetAbsCgroupPath(common.CgroupSubsysMemory, rel)
	before, err := os.Stat(dir)
	if err != nil {
		return err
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
		return fmt.Errorf("%w: %s", errAdvisorMemoryCgroupIdentityChanged, dir)
	}
	actual = strings.TrimSpace(actual)
	if actual == value {
		return nil
	}
	// The kernel rounds byte limits down to its page size.
	want, wantErr := strconv.ParseInt(value, 10, 64)
	got, gotErr := strconv.ParseInt(actual, 10, 64)
	if wantErr == nil && gotErr == nil && want >= 0 && got == want/int64(os.Getpagesize())*int64(os.Getpagesize()) {
		return nil
	}
	return fmt.Errorf("memory knob %s readback %q does not match %q", filepath.Join(dir, file), actual, value)
}

func setDefaultIsUnified(ops *cgroupOps) {
	ops.isCgroup2UnifiedMode = cgroups.IsCgroup2UnifiedMode
}
