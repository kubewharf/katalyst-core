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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// resctrlSuperMagic is RDTGROUP_SUPER_MAGIC from linux/magic.h.
const resctrlSuperMagic = 0x7655821

// Store serializes role API calls; ownership and actual settings live in resctrlfs.
type Store struct {
	roles  sets.String
	root   string
	statfs func(string, *unix.Statfs_t) error
	mkdir  func(string) error
	write  func(string, string) error
	remove func(string) error
}

// NewStoreWithRoles takes a non-empty list of unique directory suffixes.
// Only these roles can be provisioned or updated for the owning Pod.
func NewStoreWithRoles(names []string) (*Store, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: at least one resctrl role is required", ErrInvalid)
	}
	roles := sets.NewString()
	for _, name := range names {
		if !validName.MatchString(name) || roles.Has(name) {
			return nil, fmt.Errorf("%w: invalid or duplicate resctrl role %q", ErrInvalid, name)
		}
		roles.Insert(name)
	}
	return &Store{
		roles:  roles,
		root:   consts.DefaultResctrlRootDir,
		statfs: unix.Statfs,
		mkdir:  func(p string) error { return os.Mkdir(p, 0755) },
		write:  writeKnob,
		remove: os.Remove,
	}, nil
}

// lockRoot coordinates lifecycle and API operations across Store instances,
// including overlapping agents during restart. Closing the fd releases flock.
func (s *Store) lockRoot(mode int) (*os.File, error) {
	if err := s.checkMount(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.root)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock resctrl mount: %w", err)
	}
	return f, nil
}

// writeKnob writes a newline-terminated value to an existing resctrl control file.
// A short write or a close error means the caller cannot assume the update succeeded.
func writeKnob(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	data := value + "\n"
	n, err := io.WriteString(f, data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return utilerrors.NewAggregate([]error{err, f.Close()})
}

// ownerPrefix builds the directory prefix for one Pod. The trailing dot separates
// the UID from the role, so a lookup for "p1" cannot match groups owned by "p10".
func ownerPrefix(uid string) string { return consts.RoleGroupPrefix + uid + "." }

func readCPUs(dir string) (machine.CPUSet, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cpus_list"))
	if err != nil {
		return machine.CPUSet{}, err
	}
	return kernelCPUs(strings.TrimSpace(string(b)))
}

func readGroup(dir, role string, handler schemataHandler) (Group, error) {
	b, err := os.ReadFile(filepath.Join(dir, "schemata"))
	if err != nil {
		return Group{}, err
	}
	g, err := handler.Parse(string(b))
	if err != nil {
		return Group{}, err
	}
	cpus, err := readCPUs(dir)
	if err != nil {
		return Group{}, err
	}
	g.Role, g.CPUs = role, cpus.String()
	return g, nil
}

type podSnapshot struct {
	handler schemataHandler
	root    Group
	groups  map[string]Group
}

// snapshot checks the mount's capabilities even before the first group exists.
// The caller holds the mount lock throughout the operation.
func (s *Store) snapshot(uid string, handlers schemataHandlers) (*podSnapshot, error) {
	if !validName.MatchString(uid) {
		return nil, ErrInvalid
	}
	raw, err := os.ReadFile(filepath.Join(s.root, "schemata"))
	if err != nil {
		return nil, err
	}
	handler, root, err := handlers.detect(string(raw))
	if err != nil {
		return nil, err
	}
	cpus, err := readCPUs(s.root)
	if err != nil {
		return nil, err
	}
	root.CPUs = cpus.String()
	groups, err := s.readGroups(uid, handler)
	if err != nil {
		return nil, err
	}
	return &podSnapshot{handler: handler, root: root, groups: groups}, nil
}

func (s *Store) readGroups(uid string, handler schemataHandler) (map[string]Group, error) {
	dirs, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Group)
	prefix := ownerPrefix(uid)
	for _, d := range dirs {
		if !strings.HasPrefix(d.Name(), prefix) {
			continue
		}
		role := strings.TrimPrefix(d.Name(), prefix)
		if !d.IsDir() || !validName.MatchString(role) {
			return nil, ErrConflict
		}
		out[role], err = readGroup(filepath.Join(s.root, d.Name()), role, handler)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkMount verifies the backing filesystem before any role directory is managed.
func (s *Store) checkMount() error {
	var fs unix.Statfs_t
	if err := s.statfs(s.root, &fs); err != nil {
		return fmt.Errorf("%w: statfs %s: %v", ErrUnsupported, s.root, err)
	}
	if fs.Type != resctrlSuperMagic {
		return ErrUnsupported
	}
	return nil
}

// ordered sorts groups by role so API responses and batch writes have a stable order.
func ordered(m map[string]Group) []Group {
	g := make([]Group, 0, len(m))
	for _, v := range m {
		g = append(g, v)
	}
	sort.Slice(g, func(i, j int) bool { return g[i].Role < g[j].Role })
	return g
}

// Get reads all groups owned by the Pod from the kernel, in role order.
// It returns an empty slice if the Pod has not created any groups.
func (s *Store) Get(uid string) ([]Group, error) {
	lock, err := s.lockRoot(unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	snapshot, err := s.snapshot(uid, supportedSchemata)
	if err != nil {
		return nil, err
	}
	return ordered(snapshot.groups), nil
}

// SetCPUs replaces cpus_list for the named roles without changing their schemata.
// CPU lists must be disjoint and within allowed. To move a CPU between two roles,
// include both in the request; roles outside the batch retain their CPUs.
func (s *Store) SetCPUs(uid string, groups []CPUGroup, allowed machine.CPUSet) ([]Group, error) {
	want := make(map[string]Group, len(groups))
	used := machine.NewCPUSet()
	for _, g := range groups {
		cpus, err := ParseCPUList(g.CPUs)
		if _, dup := want[g.Role]; dup || !s.roles.Has(g.Role) || err != nil || !used.Intersection(cpus).IsEmpty() {
			return nil, ErrInvalid
		}
		if !cpus.IsSubsetOf(allowed) {
			return nil, ErrDenied
		}
		used = used.Union(cpus)
		want[g.Role] = Group{Role: g.Role, CPUs: cpus.String()}
	}
	return s.apply(uid, want, allowed, nil)
}

// SetSchemata applies the requested limits to the domains on this mount.
// Each target group's current CPUs must be within the allowed set.
func (s *Store) SetSchemata(uid string, groups []SchemaGroup, allowed machine.CPUSet) ([]Group, error) {
	want := make(map[string]Group, len(groups))
	limits := make(map[string]SchemaGroup, len(groups))
	for _, g := range groups {
		if _, dup := want[g.Role]; dup || !s.roles.Has(g.Role) {
			return nil, ErrInvalid
		}
		want[g.Role] = Group{Role: g.Role}
		limits[g.Role] = g
	}
	return s.apply(uid, want, allowed, limits)
}

// apply updates existing groups only. The owner check, writes and readback
// share the same mount lock as provisioning and removal.
func (s *Store) apply(uid string, want map[string]Group, allowed machine.CPUSet, limits map[string]SchemaGroup) ([]Group, error) {
	if len(want) == 0 || len(want) > s.roles.Len() {
		return nil, ErrInvalid
	}
	handlers, err := supportedSchemata.forRequest(limits)
	if err != nil {
		return nil, err
	}
	lock, err := s.lockRoot(unix.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	snapshot, err := s.snapshot(uid, handlers)
	if err != nil {
		return nil, err
	}
	before := snapshot.groups
	if len(before) == 0 {
		return nil, ErrPodNotReady
	}
	if err := s.checkOwner(uid); err != nil {
		return nil, err
	}
	if len(before) != s.roles.Len() {
		return nil, ErrPodNotReady
	}
	// The kernel moves a CPU out of its old group when it is assigned to a new one.
	// Only the root group and roles named in this batch may supply CPUs.
	available, _ := kernelCPUs(snapshot.root.CPUs)
	for role := range want {
		cpus, _ := kernelCPUs(before[role].CPUs)
		if !cpus.IsSubsetOf(allowed) {
			return nil, ErrDenied
		}
		available = available.Union(cpus)
		if limit, ok := limits[role]; ok {
			want[role] = snapshot.handler.Build(snapshot.root, limit)
		}
	}
	if limits == nil {
		for _, g := range want {
			cpus, _ := kernelCPUs(g.CPUs)
			if !cpus.IsSubsetOf(available) {
				return nil, ErrConflict
			}
		}
	}
	field := "schemata"
	value := snapshot.handler.Format
	if limits == nil {
		field = "cpus_list"
		value = func(g Group) string { return g.CPUs }
	}
	targets := ordered(want)
	dir := func(role string) string { return filepath.Join(s.root, ownerPrefix(uid)+role) }
	// A CPU write can move CPUs out of a sibling before that sibling is written.
	dirty := false
	fail := func(cause error) ([]Group, error) {
		if !dirty {
			return nil, cause
		}
		var restoreErrors []error
		for _, g := range targets {
			restoreErrors = append(restoreErrors, s.write(filepath.Join(dir(g.Role), field), value(before[g.Role])))
		}
		for _, g := range targets {
			got, err := readGroup(dir(g.Role), g.Role, snapshot.handler)
			if err != nil || value(got) != value(before[g.Role]) {
				restoreErrors = append(restoreErrors, fmt.Errorf("readback after rollback failed for %s: %v", g.Role, err))
			}
		}
		if rollback := utilerrors.NewAggregate(restoreErrors); rollback != nil {
			return nil, fmt.Errorf("%w: original: %v; restore: %v", ErrRollback, cause, rollback)
		}
		return nil, cause
	}
	for _, g := range targets {
		if value(before[g.Role]) == value(g) {
			continue
		}
		dirty = true
		if err := s.write(filepath.Join(dir(g.Role), field), value(g)); err != nil {
			return fail(err)
		}
	}
	after, err := s.readGroups(uid, snapshot.handler)
	if err != nil {
		return fail(err)
	}
	for _, g := range targets {
		if got, ok := after[g.Role]; !ok || value(got) != value(g) {
			return fail(fmt.Errorf("%s readback mismatch for %s", field, g.Role))
		}
	}
	return ordered(after), nil
}
