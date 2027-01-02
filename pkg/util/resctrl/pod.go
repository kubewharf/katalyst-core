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
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/kubewharf/katalyst-core/pkg/consts"
)

// EnsurePod creates missing roles with the kernel's initial schemata and empty
// cpus_list. It never rewrites a role that has already been configured through the API.
func (s *Store) EnsurePod(uid string) error {
	if !validName.MatchString(uid) {
		return ErrInvalid
	}
	lock, err := s.lockRoot(unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := s.checkOwner(uid); err != nil {
		return err
	}
	snapshot, err := s.snapshot(uid, supportedSchemata)
	if err != nil {
		return err
	}
	var created []string
	for _, role := range s.roles.List() {
		if _, ok := snapshot.groups[role]; ok {
			continue
		}
		dir := filepath.Join(s.root, ownerPrefix(uid)+role)
		if err := s.mkdir(dir); err != nil {
			// Undo only directories created by this call. The next sync retries.
			errs := []error{fmt.Errorf("create %s: %w", role, err)}
			for _, path := range created {
				errs = append(errs, s.remove(path))
			}
			return utilerrors.NewAggregate(errs)
		}
		created = append(created, dir)
	}
	return nil
}

// ownedRoles lists only directories in the reserved <prefix><uid>.<role>
// namespace. It does not depend on readable schemata to clean up an old group.
func (s *Store) ownedRoles() (map[string][]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	owners := make(map[string][]string)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), consts.RoleGroupPrefix) {
			continue
		}
		uid, role, ok := strings.Cut(strings.TrimPrefix(e.Name(), consts.RoleGroupPrefix), ".")
		if ok && validName.MatchString(uid) && validName.MatchString(role) {
			owners[uid] = append(owners[uid], role)
		}
	}
	return owners, nil
}

// checkOwner is called under the mount lock. A surviving directory reserves
// the node for its UID, including after a partial removal or agent restart.
func (s *Store) checkOwner(uid string) error {
	owners, err := s.ownedRoles()
	if err != nil {
		return err
	}
	for owner, roles := range owners {
		if owner != uid {
			return fmt.Errorf("%w: node groups belong to %s", ErrConflict, owner)
		}
		for _, role := range roles {
			if !s.roles.Has(role) {
				return fmt.Errorf("%w: legacy role %s for %s", ErrConflict, role, owner)
			}
		}
	}
	return nil
}

// PodRoles discovers existing roles, including groups left behind by a previous agent.
func (s *Store) PodRoles() (map[string][]string, error) {
	lock, err := s.lockRoot(unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	return s.ownedRoles()
}

// RemovePod removes all roles owned by this UID, including legacy roles, then
// verifies removal. Partial failures can be retried without releasing the owner.
func (s *Store) RemovePod(uid string) error {
	if !validName.MatchString(uid) {
		return ErrInvalid
	}
	lock, err := s.lockRoot(unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	owners, err := s.ownedRoles()
	if err != nil {
		return err
	}
	var errs []error
	for _, role := range owners[uid] {
		if err := s.remove(filepath.Join(s.root, ownerPrefix(uid)+role)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove role %s: %w", role, err))
		}
	}
	remaining, err := s.ownedRoles()
	if err != nil {
		errs = append(errs, fmt.Errorf("verify Pod %s removal: %w", uid, err))
	} else if len(remaining[uid]) != 0 {
		errs = append(errs, fmt.Errorf("Pod %s roles remain after removal: %v", uid, remaining[uid]))
	}
	return utilerrors.NewAggregate(errs)
}
