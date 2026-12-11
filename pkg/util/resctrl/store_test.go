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

package resctrl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

const fixtureSchema = "L3:1=fff;2=fff\nL3_MAX:1=100;2=100\nMB:3=100;5=100\n"

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStoreWithRoles([]string{"group0", "group1"})
	require.NoError(t, err)
	return s
}

// fixture models resctrlfs in a temporary directory: creating a group exposes its
// control files, assigning a CPU moves it, and writing schemata preserves other resources.
func fixture(t *testing.T) *Store {
	t.Helper()
	return fixtureWithStore(t, newTestStore(t))
}

func fixtureWithStore(t *testing.T, s *Store) *Store {
	t.Helper()
	s.root = t.TempDir()
	s.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Type = resctrlSuperMagic
		return nil
	}
	put := func(path, data string) { t.Helper(); require.NoError(t, os.WriteFile(path, []byte(data), 0600)) }
	initGroup := func(dir, cpus string) {
		put(filepath.Join(dir, "cpus_list"), cpus+"\n")
		put(filepath.Join(dir, "schemata"), fixtureSchema)
	}
	initGroup(s.root, "0-15")
	s.mkdir = func(dir string) error {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		initGroup(dir, "")
		return nil
	}
	readCPUs := func(dir string) machine.CPUSet {
		buf, err := os.ReadFile(filepath.Join(dir, "cpus_list"))
		require.NoError(t, err)
		v, err := kernelCPUs(strings.TrimSpace(string(buf)))
		require.NoError(t, err)
		return v
	}
	s.write = func(path, data string) error {
		if filepath.Base(path) == "schemata" {
			put(path, "L3:1=fff;2=fff\n"+data+"\n")
			return nil
		}
		target := filepath.Dir(path)
		newSet, err := kernelCPUs(data)
		require.NoError(t, err)
		released := readCPUs(target).Difference(newSet)
		entries, err := os.ReadDir(s.root)
		require.NoError(t, err)
		for _, e := range entries {
			dir := filepath.Join(s.root, e.Name())
			if !e.IsDir() || dir == target {
				continue
			}
			put(filepath.Join(dir, "cpus_list"), readCPUs(dir).Difference(newSet).String()+"\n")
		}
		put(filepath.Join(s.root, "cpus_list"), readCPUs(s.root).Union(released).Difference(newSet).String()+"\n")
		put(path, data+"\n")
		return nil
	}
	s.remove = func(dir string) error {
		put(filepath.Join(s.root, "cpus_list"), readCPUs(s.root).Union(readCPUs(dir)).String()+"\n")
		return os.RemoveAll(dir)
	}
	return s
}

// TestCPUAndSchemaAreIndependent checks that a CPU update preserves limits and
// can move CPUs between roles only when both owners participate in the batch.
func TestCPUAndSchemaAreIndependent(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("p1"))
	require.ErrorIs(t, s.EnsurePod("other"), ErrConflict)
	allowed := machine.MustParse("2-15")
	schema := []SchemaGroup{{"group1", 100, 100}, {"group0", 15, 45}}
	cpus := []CPUGroup{{"group1", "2-3"}, {"group0", "4-7"}}
	g, err := s.SetSchemata("p1", schema, allowed)
	require.NoError(t, err)
	require.Empty(t, g[0].CPUs)
	g, err = s.SetCPUs("p1", cpus, allowed)
	require.NoError(t, err)
	require.Equal(t, Group{"group0", "4-7", map[int]int{1: 15, 2: 15}, map[int]int{3: 45, 5: 45}}, g[0])
	raw, err := os.ReadFile(filepath.Join(s.root, ownerPrefix("p1")+"group0", "schemata"))
	require.NoError(t, err)
	require.Contains(t, string(raw), "L3:1=fff;2=fff")
	_, err = s.SetCPUs("p1", []CPUGroup{{"group1", "2-4"}}, allowed)
	require.ErrorIs(t, err, ErrConflict)
	_, err = s.SetCPUs("other", []CPUGroup{{"group1", "2-3"}}, allowed)
	require.ErrorIs(t, err, ErrPodNotReady)
	_, err = s.SetCPUs("other", []CPUGroup{{"group1", "0-1"}}, allowed)
	require.ErrorIs(t, err, ErrDenied)
	other, err := s.Get("other")
	require.NoError(t, err)
	require.Empty(t, other)
	g, err = s.SetCPUs("p1", []CPUGroup{{"group1", "4-7"}, {"group0", "2-3"}}, allowed)
	require.NoError(t, err)
	require.Equal(t, "4-7", g[1].CPUs)
	require.Equal(t, "2-3", g[0].CPUs)
	s.write = func(string, string) error { t.Fatal("repeat request must not write"); return nil }
	_, err = s.SetSchemata("p1", schema, allowed)
	require.NoError(t, err)
}

// TestFailedBatchRestoresImplicitCPUTransfers fails the second CPU write after
// the first has moved CPUs, then checks that the original owners are restored.
func TestFailedBatchRestoresImplicitCPUTransfers(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("p1"))
	allowed := machine.MustParse("2-15")
	before, err := s.SetCPUs("p1", []CPUGroup{{"group0", "2-3"}, {"group1", "4-5"}}, allowed)
	require.NoError(t, err)
	write := s.write
	s.write = func(path, value string) error {
		if strings.Contains(path, ".group1/") && value == "2-3" {
			return errors.New("second write failed")
		}
		return write(path, value)
	}
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "4-5"}, {"group1", "2-3"}}, allowed)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRollback)
	after, err := s.Get("p1")
	require.NoError(t, err)
	require.Equal(t, before, after)
	rootCPUs, err := readCPUs(s.root)
	require.NoError(t, err)
	require.Equal(t, "0-1,6-15", rootCPUs.String())
}

// TestReadbackMismatchAndUnsupportedSchema checks that a silently ignored write
// is detected and that a node without L3_MAX cannot accept role updates.
func TestReadbackMismatchAndUnsupportedSchema(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("p1"))
	allowed := machine.MustParse("2-15")
	s.write = func(string, string) error { return nil }
	_, err := s.SetSchemata("p1", []SchemaGroup{{"group0", 15, 45}}, allowed)
	require.Error(t, err)
	got, err := s.Get("p1")
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, map[int]int{1: 100, 2: 100}, got[0].L3Max)
	require.NoError(t, os.WriteFile(filepath.Join(s.root, "schemata"), []byte("L3:0=fff\nMB:0=100\n"), 0600))
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "3"}}, allowed)
	require.ErrorIs(t, err, ErrUnsupported)
}

// TestStoreRejectsNonResctrlFilesystem checks that control files with the right
// names cannot make an ordinary directory pass the mount check.
func TestStoreRejectsNonResctrlFilesystem(t *testing.T) {
	s := newTestStore(t)
	s.root = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(s.root, "schemata"), []byte(fixtureSchema), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(s.root, "cpus_list"), []byte("0-15\n"), 0600))

	_, err := s.Get("p1")
	require.ErrorIs(t, err, ErrUnsupported)
	allowed := machine.MustParse("2-15")
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "3"}}, allowed)
	require.ErrorIs(t, err, ErrUnsupported)
	_, err = s.SetSchemata("p1", []SchemaGroup{{"group0", 15, 45}}, allowed)
	require.ErrorIs(t, err, ErrUnsupported)
	_, err = os.Stat(filepath.Join(s.root, ownerPrefix("p1")+"group0"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestRejectInvalidInputsBeforeCreatingGroups verifies that rejected input leaves no role directories.
func TestRejectInvalidInputsBeforeCreatingGroups(t *testing.T) {
	s := fixture(t)
	allow := machine.MustParse("0-15")
	for _, groups := range [][]CPUGroup{
		{{"../root", "0"}}, {{"group0", "2-1"}}, {{"group0", "1-2-3"}}, {{"group0", "1-2147483647"}},
		{{"group0", "1-2"}, {"group1", "2-3"}}, {{"group0", "1"}, {"group0", "2"}}, nil,
	} {
		_, err := s.SetCPUs("p1", groups, allow)
		require.ErrorIs(t, err, ErrInvalid)
	}
	_, err := s.SetSchemata("p1", []SchemaGroup{{"group0", 15, 101}}, allow)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = s.SetCPUs("../bad", []CPUGroup{{"group0", "3"}}, allow)
	require.ErrorIs(t, err, ErrInvalid)
	got, err := s.Get("p1")
	require.NoError(t, err)
	require.Empty(t, got)
}

// TestPodGroupLifecycle exercises the actual directory namespace across an
// agent restart and a verified handoff to the replacement Pod.
func TestPodGroupLifecycle(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("p1"))
	require.ErrorIs(t, s.EnsurePod("p10"), ErrConflict)
	got, err := s.Get("p1")
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, g := range got {
		require.Empty(t, g.CPUs)
		require.Equal(t, map[int]int{1: 100, 2: 100}, g.L3Max)
		require.Equal(t, map[int]int{3: 100, 5: 100}, g.MB)
	}
	allowed := machine.MustParse("2-15")
	_, err = s.SetSchemata("p1", []SchemaGroup{{"group0", 15, 45}}, allowed)
	require.NoError(t, err)
	before, err := s.SetCPUs("p1", []CPUGroup{{"group1", "2-3"}}, allowed)
	require.NoError(t, err)
	restarted := newTestStore(t)
	restarted.root, restarted.statfs, restarted.mkdir, restarted.remove = s.root, s.statfs, s.mkdir, s.remove
	require.ErrorIs(t, restarted.EnsurePod("p10"), ErrConflict)
	require.NoError(t, restarted.EnsurePod("p1"))
	got, err = restarted.Get("p1")
	require.NoError(t, err)
	require.Equal(t, before, got)

	foreign := []string{"p1", ownerPrefix("malformed") + "bad.role"}
	for _, name := range foreign {
		require.NoError(t, os.Mkdir(filepath.Join(s.root, name), 0755))
	}
	owned, err := restarted.PodRoles()
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"p1": {"group0", "group1"}}, owned)
	require.NoError(t, restarted.RemovePod("p1"))
	require.NoError(t, restarted.RemovePod("p1"))
	for _, name := range foreign {
		_, err := os.Stat(filepath.Join(s.root, name))
		require.NoError(t, err)
	}
	rootCPUs, err := readCPUs(s.root)
	require.NoError(t, err)
	require.Equal(t, "0-15", rootCPUs.String())
	_, err = s.SetCPUs("p1", []CPUGroup{{"group1", "8"}}, allowed)
	require.ErrorIs(t, err, ErrPodNotReady)
	_, err = s.SetSchemata("p1", []SchemaGroup{{"group1", 15, 45}}, allowed)
	require.ErrorIs(t, err, ErrPodNotReady)
}

// TestPodGroupRetries verifies that failed creation and partial removal can be retried.
func TestPodGroupRetries(t *testing.T) {
	s := fixture(t)
	mkdir := s.mkdir
	s.mkdir = func(p string) error {
		if strings.HasSuffix(p, ".group1") {
			return errors.New("no group slots")
		}
		return mkdir(p)
	}
	require.Error(t, s.EnsurePod("p1"))
	owned, err := s.PodRoles()
	require.NoError(t, err)
	require.Empty(t, owned)
	s.mkdir = mkdir
	require.NoError(t, s.EnsurePod("p1"))
	remove := s.remove
	s.remove = func(p string) error {
		if strings.HasSuffix(p, ".group1") {
			return errors.New("busy")
		}
		return remove(p)
	}
	require.Error(t, s.RemovePod("p1"))
	owned, err = s.PodRoles()
	require.NoError(t, err)
	require.Equal(t, []string{"group1"}, owned["p1"])
	require.ErrorIs(t, s.EnsurePod("p2"), ErrConflict)
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "3"}}, machine.MustParse("2-15"))
	require.ErrorIs(t, err, ErrPodNotReady)
	_, err = s.SetSchemata("p1", []SchemaGroup{{"group1", 15, 45}}, machine.MustParse("2-15"))
	require.ErrorIs(t, err, ErrPodNotReady)
	s.remove = remove
	require.NoError(t, s.RemovePod("p1"))
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "2"}}, machine.MustParse("2-15"))
	require.ErrorIs(t, err, ErrPodNotReady)
}

// TestPodRemovalVerifiesDirectories checks that a successful return or ENOENT
// from the removal operation is insufficient if an owned directory still exists.
func TestPodRemovalVerifiesDirectories(t *testing.T) {
	for _, removalErr := range []error{nil, os.ErrNotExist} {
		s := fixture(t)
		require.NoError(t, s.EnsurePod("p1"))
		require.ErrorIs(t, s.EnsurePod("p10"), ErrConflict)
		remove := s.remove
		s.remove = func(string) error { return removalErr }
		require.ErrorContains(t, s.RemovePod("p1"), "roles remain after removal")
		require.ErrorIs(t, s.EnsurePod("p10"), ErrConflict)
		s.remove = remove
		require.NoError(t, s.RemovePod("p1"))
		require.NoError(t, s.EnsurePod("p10"))
		owners, err := s.PodRoles()
		require.NoError(t, err)
		require.Equal(t, map[string][]string{"p10": {"group0", "group1"}}, owners)
	}
}

// TestNodePodGroupLifecycle exercises real resctrlfs on an explicitly selected
// MPAM test node. It never assigns CPUs, modifies the root group, or removes other owners.
func TestNodePodGroupLifecycle(t *testing.T) {
	if os.Getenv("KATALYST_TEST_RESCTRL_NODE") != "1" {
		t.Skip("set KATALYST_TEST_RESCTRL_NODE=1 on a dedicated MPAM test node with two free control groups")
	}
	s := newTestStore(t)
	uid := string(uuid.NewUUID())
	t.Cleanup(func() { require.NoError(t, s.RemovePod(uid)) })
	require.NoError(t, s.EnsurePod(uid))
	got, err := s.Get(uid)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "group0", got[0].Role)
	require.Equal(t, "group1", got[1].Role)
	for _, g := range got {
		require.Empty(t, g.CPUs)
		require.NotEmpty(t, g.L3Max)
		require.NotEmpty(t, g.MB)
	}
	require.NoError(t, s.RemovePod(uid))
	got, err = s.Get(uid)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestIndependentStoresClaimOneOwner(t *testing.T) {
	first := fixture(t)
	second := newTestStore(t)
	second.root, second.statfs, second.mkdir = first.root, first.statfs, first.mkdir
	start := make(chan struct{})
	results := make(chan error, 2)
	for uid, store := range map[string]*Store{"old": first, "new": second} {
		go func(uid string, store *Store) { <-start; results <- store.EnsurePod(uid) }(uid, store)
	}
	close(start)
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, ErrConflict)
	owners, err := first.PodRoles()
	require.NoError(t, err)
	require.Len(t, owners, 1)
	for _, roles := range owners {
		require.ElementsMatch(t, []string{"group1", "group0"}, roles)
	}
}

func TestPUTCannotCreateRolesOrWriteLegacyLayout(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("old"))
	allowed := machine.MustParse("2-15")
	_, err := s.SetCPUs("old", []CPUGroup{{"group1", "2"}, {"custom", "3"}}, allowed)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = s.SetSchemata("old", []SchemaGroup{{"custom", 15, 45}}, allowed)
	require.ErrorIs(t, err, ErrInvalid)
	groups, err := s.Get("old")
	require.NoError(t, err)
	require.Len(t, groups, 2)
	for _, g := range groups {
		require.Empty(t, g.CPUs)
	}
	require.NoError(t, s.mkdir(filepath.Join(s.root, ownerPrefix("old")+"custom")))
	require.ErrorIs(t, s.EnsurePod("new"), ErrConflict)
	_, err = s.SetCPUs("old", []CPUGroup{{"group1", "2"}}, allowed)
	require.ErrorIs(t, err, ErrConflict)
	require.NoError(t, s.RemovePod("old"))
	require.NoError(t, s.EnsurePod("new"))
	_, err = s.SetSchemata("old", []SchemaGroup{{"group1", 15, 45}}, allowed)
	require.ErrorIs(t, err, ErrPodNotReady)
}

func TestRejectInvalidRoleNames(t *testing.T) {
	for _, roles := range [][]string{nil, {}, {""}, {"a", "b", "a"}, {"../a", "b"}, {"a", "b.c"}} {
		_, err := NewStoreWithRoles(roles)
		require.ErrorIs(t, err, ErrInvalid)
	}
}

func TestStoreWithCustomRoles(t *testing.T) {
	names := []string{"foreground", "background", "batch"}
	store, err := NewStoreWithRoles(names)
	require.NoError(t, err)
	names[0] = "other" // The store owns an independent copy of the allowed names.
	s := fixtureWithStore(t, store)
	require.NoError(t, s.EnsurePod("p1"))
	owned, err := s.PodRoles()
	require.NoError(t, err)
	require.Equal(t, []string{"background", "batch", "foreground"}, owned["p1"])
	allowed := machine.MustParse("2-15")
	cpus := []CPUGroup{{"foreground", "2-3"}, {"background", "4"}, {"batch", "5"}}
	groups, err := s.SetCPUs("p1", cpus, allowed)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	require.Equal(t, "5", groups[1].CPUs)
	limits := []SchemaGroup{{"background", 20, 30}, {"batch", 40, 50}, {"foreground", 100, 100}}
	groups, err = s.SetSchemata("p1", limits, allowed)
	require.NoError(t, err)
	require.Equal(t, 40, groups[1].L3Max[1])
	_, err = s.SetCPUs("p1", []CPUGroup{{"group0", "4"}}, allowed)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = s.SetSchemata("p1", []SchemaGroup{{"other", 20, 30}}, allowed)
	require.ErrorIs(t, err, ErrInvalid)

	// A partial layout blocks writes until the missing directory is restored.
	require.NoError(t, s.remove(filepath.Join(s.root, ownerPrefix("p1")+"background")))
	_, err = s.SetCPUs("p1", cpus, allowed)
	require.ErrorIs(t, err, ErrPodNotReady)
	require.NoError(t, s.EnsurePod("p1"))
	restored, err := s.Get("p1")
	require.NoError(t, err)
	require.Len(t, restored, 3)
	require.Equal(t, groups[1:], restored[1:])

	// A new layout can take over after the previous owner has been removed.
	next, err := NewStoreWithRoles([]string{"solo"})
	require.NoError(t, err)
	next.root, next.statfs, next.mkdir = s.root, s.statfs, s.mkdir
	require.ErrorIs(t, next.EnsurePod("p1"), ErrConflict)
	require.ErrorIs(t, next.EnsurePod("p2"), ErrConflict)
	require.NoError(t, s.RemovePod("p1"))
	require.NoError(t, next.EnsurePod("p2"))
	groups, err = next.SetCPUs("p2", []CPUGroup{{"solo", "2-4"}}, allowed)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, "solo", groups[0].Role)
}
