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

package resctrl

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	qrmresctrl "github.com/kubewharf/katalyst-core/pkg/config/agent/qrm/resctrl"
	resctrlutil "github.com/kubewharf/katalyst-core/pkg/util/resctrl"
)

func writeReconcileClosFixture(t *testing.T, root, name, mask string) string {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(path, resctrlutil.MonGroupsDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, tasks), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(path, cpus), []byte(mask), 0o644))
	return path
}

func TestReconcileClosKernelZeroBitmap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mask string
		keep bool
	}{
		{"00000000\n", false},
		{"00000000,00000000\n", false},
		{"00000001\n", true},
		{"00000000,00000001\n", true},
		{"not-a-mask\n", true},
		{"00000000,\n", true},
	} {
		tc := tc
		t.Run(tc.mask, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := writeReconcileClosFixture(t, root, "stale", tc.mask)
			m := newEnabledManager(root, &qrmresctrl.ResctrlConfig{})
			require.NoError(t, m.ReconcileClos(ClosReconcileState{}))
			_, err := os.Stat(path)
			if tc.keep {
				require.NoError(t, err, "occupied or invalid evidence must preserve the CLOS")
			} else {
				require.True(t, os.IsNotExist(err), "kernel-format empty CLOS must be removed")
			}
		})
	}
}

func TestReconcileClosReleasesCapacityBeforeCreate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stale := writeReconcileClosFixture(t, root, "stale", "")
	protected := writeReconcileClosFixture(t, root, "protected", "")
	occupied := writeReconcileClosFixture(t, root, "occupied", "1\n")
	m := newEnabledManager(root, &qrmresctrl.ResctrlConfig{SkipCleanupClosIDs: sets.NewString("protected")})
	attempts := 0
	m.mkdir = func(path string, mode os.FileMode) error {
		attempts++
		if _, err := os.Stat(stale); err == nil {
			return syscall.ENOSPC
		}
		return os.Mkdir(path, mode)
	}
	require.NoError(t, m.ReconcileClos(ClosReconcileState{ExpectedClosIDs: sets.NewString("expected")}))
	require.Equal(t, 1, attempts)
	require.DirExists(t, filepath.Join(root, "expected"))
	require.DirExists(t, protected)
	require.DirExists(t, occupied)
	require.NoDirExists(t, stale)
}

type occupancyChangeLifecycle struct {
	fakeClosInvalidator
	before func()
}

func (l *occupancyChangeLifecycle) RunClosLifecycle(id string, update func() (bool, error)) error {
	l.before()
	changed, err := update()
	if err == nil && changed {
		l.InvalidateClos(id)
	}
	return err
}

func TestReconcileClosRechecksOccupancyInsideLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := writeReconcileClosFixture(t, root, "stale", "")
	l := &occupancyChangeLifecycle{before: func() {
		require.NoError(t, os.WriteFile(filepath.Join(path, cpus), []byte("1\n"), 0o644))
	}}
	m := newEnabledManager(root, &qrmresctrl.ResctrlConfig{})
	m.invalidator = l
	require.NoError(t, m.ReconcileClos(ClosReconcileState{}))
	require.DirExists(t, path, "new occupancy before lifecycle lock must prevent deletion")
	require.Empty(t, l.closIDs, "skipped deletion must not invalidate state")
}
