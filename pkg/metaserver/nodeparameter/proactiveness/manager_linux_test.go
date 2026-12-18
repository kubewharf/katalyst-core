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

package proactiveness

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	procfs "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"
)

func TestHostPathCapturedAndMissingNeverCreated(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "proactiveness")
	previous := procfs.VMCompactionProactivenessPath
	procfs.VMCompactionProactivenessPath = path
	defer func() { procfs.VMCompactionProactivenessPath = previous }()
	value := int64(20)
	m := NewManager()
	procfs.VMCompactionProactivenessPath = filepath.Join(t.TempDir(), "unused")
	if err := m.UpdateBaseline(&value); err != nil {
		t.Fatal(err)
	}
	if err := m.manager.Reconcile(); err == nil {
		t.Fatal("missing sysctl accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing file created: %v", err)
	}
	if err := os.WriteFile(path, []byte("20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.manager.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Renew(context.Background(), "pod", 0, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.ClearOverrides(); err != nil {
		t.Fatal(err)
	}
	bytes, err := os.ReadFile(path)
	if err != nil || string(bytes) != "20\n" {
		t.Fatalf("restore: %q %v", bytes, err)
	}
	if _, err := os.Stat(procfs.VMCompactionProactivenessPath); !os.IsNotExist(err) {
		t.Fatalf("path not captured: %v", err)
	}
}
