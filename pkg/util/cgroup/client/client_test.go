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

package client

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cgcommon "github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
)

func TestCoreCgroupClientReadCPUSetDoesNotRequireUnrelatedFiles(t *testing.T) {
	t.Parallel()

	// The mount point is process-global; keep this fixture out of parallel readers.
	const childEnv = "KATALYST_CGROUP_READ_CPUSET_TEST"
	if os.Getenv(childEnv) != t.Name() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated cgroup read: %v\n%s", err, output)
		}
		return
	}
	old := cgcommon.CgroupFSMountPoint
	cgcommon.CgroupFSMountPoint = t.TempDir()
	t.Cleanup(func() { cgcommon.CgroupFSMountPoint = old })
	root := cgcommon.GetKubernetesAbsCgroupPath(cgcommon.CgroupSubsysCPUSet, "pod")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpuset.cpus"), []byte("2-3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := (coreCgroupClient{}).ReadCPUSet(context.Background(), "pod")
	if err != nil || got.String() != "2-3" {
		t.Fatalf("CPU-only read=%s err=%v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpuset.cpus"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = (coreCgroupClient{}).ReadCPUSet(context.Background(), "pod")
	if err != nil || !got.IsEmpty() {
		t.Fatalf("empty configured cpuset=%s err=%v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = (coreCgroupClient{}).ReadCPUSet(ctx, "missing")
	if !errors.Is(err, context.Canceled) || !got.IsEmpty() {
		t.Fatalf("canceled read=%s err=%v", got, err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpuset.cpus"), []byte("invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = (coreCgroupClient{}).ReadCPUSet(context.Background(), "pod")
	if err == nil || !got.IsEmpty() {
		t.Fatalf("invalid CPU accepted=%s err=%v", got, err)
	}
}

func TestNewCgroupClient_ReturnsCachedClient(t *testing.T) {
	t.Parallel()

	c := NewCgroupClient()
	if c == nil {
		t.Fatalf("NewCgroupClient() = nil")
	}
	switch c.(type) {
	case *cachedCgroupClient, *identityBoundCachedCgroupClient, *identityAndControllerCachedCgroupClient:
	default:
		t.Fatalf("NewCgroupClient() type = %T, want a cached cgroup client", c)
	}
}

func TestNewCachedCgroupClient_PanicsOnNilInner(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("NewCachedCgroupClient(nil) must panic")
		}
	}()
	_ = NewCachedCgroupClient(nil)
}

func TestCoreCgroupClient_ApplyCPUSet_NilDataRejected(t *testing.T) {
	t.Parallel()

	err := NewCgroupClient().ApplyCPUSet(context.Background(), "kubepods", nil)
	if err == nil {
		t.Fatalf("ApplyCPUSet(nil) must fail")
	}
	if !strings.Contains(err.Error(), "nil data") {
		t.Fatalf("error must mention nil data, got: %v", err)
	}
}

func TestCoreCgroupClient_ApplyCPU_NilDataRejected(t *testing.T) {
	t.Parallel()

	err := NewCgroupClient().ApplyCPU(context.Background(), "kubepods", nil)
	if err == nil {
		t.Fatalf("ApplyCPU(nil) must fail")
	}
	if !strings.Contains(err.Error(), "nil data") {
		t.Fatalf("error must mention nil data, got: %v", err)
	}
}

func TestCoreCgroupClient_AttachPID_InvalidPIDRejected(t *testing.T) {
	t.Parallel()

	c := NewCgroupClient()
	for _, pid := range []int{0, -1, -1000} {
		if err := c.AttachPID(context.Background(), "kubepods", pid); err == nil {
			t.Fatalf("AttachPID(%d) must fail", pid)
		}
	}
}

func TestIsSlowAttachPID_Boundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		elapsed time.Duration
		want    bool
	}{
		{name: "below threshold", elapsed: slowAttachPIDThreshold - time.Nanosecond, want: false},
		{name: "at threshold", elapsed: slowAttachPIDThreshold, want: true},
		{name: "above threshold", elapsed: slowAttachPIDThreshold + time.Nanosecond, want: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := isSlowAttachPID(tt.elapsed); got != tt.want {
				t.Fatalf("isSlowAttachPID(%s) = %t, want %t", tt.elapsed, got, tt.want)
			}
		})
	}
}

func TestCoreCgroupClient_Version_ReturnsKnownEnum(t *testing.T) {
	t.Parallel()

	got := NewCgroupClient().Version(context.Background())
	if got != CgroupVersionV1 && got != CgroupVersionV2 {
		t.Fatalf("Version() = %q, want %q or %q", got, CgroupVersionV1, CgroupVersionV2)
	}
}

func TestCoreCgroupClient_StatCPUSet_MissingPathSurfacesError(t *testing.T) {
	t.Parallel()

	_, _, err := NewCgroupClient().StatCPUSet(context.Background(), "/definitely/not/a/real/cgroup/path")
	if err == nil {
		t.Fatalf("StatCPUSet on missing path must error")
	}
}

func TestCoreCgroupClient_StatDir_MissingPathSurfacesError(t *testing.T) {
	t.Parallel()

	_, err := NewCgroupClient().StatDir(context.Background(), "/definitely/not/a/real/cgroup/path")
	if err == nil {
		t.Fatalf("StatDir on missing path must error")
	}
}

func TestCoreCgroupClient_ReadCPUSetPartition_ErrNotSupportedOnMissing(t *testing.T) {
	t.Parallel()

	_, err := NewCgroupClient().ReadCPUSetPartition(context.Background(), "/definitely/not/a/real/cgroup/path")
	if err == nil {
		t.Fatalf("ReadCPUSetPartition on missing path must error")
	}
	if !errors.Is(err, cgcommon.ErrNotSupported) {
		t.Fatalf("ReadCPUSetPartition error = %v, want ErrNotSupported-compatible", err)
	}
}
