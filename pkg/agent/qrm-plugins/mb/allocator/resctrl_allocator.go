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

package allocator

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pkg/errors"
	"github.com/spf13/afero"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/mb/plan"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/util/external/rdt"
)

const (
	fileSchemata      = "schemata"
	defaultCCDMBValue = 256_000
	mbUnitAMD         = 1_000 / 8
)

type resctrlAllocator struct {
	fs         afero.Fs
	rdtManager rdt.RDTManager
}

func validatePath(name string) error {
	switch {
	case len(name) == 0:
		return errors.New("invalid empty name")
	case strings.ContainsRune(name, '/'):
		if name == "/" {
			return nil
		}
		return fmt.Errorf("invalid multi-folder path %s", name)
	default:
		return nil
	}
}

func (r *resctrlAllocator) getResctrlControlGroups() ([]string, error) {
	fileInfos, err := afero.ReadDir(r.fs, consts.DefaultResctrlRootDir)
	if err != nil {
		return nil, errors.Wrap(err, "failed to read resctrl directory")
	}

	result := []string{"/"}
	for _, fileInfo := range fileInfos {
		if fileInfo.IsDir() {
			subFolder := fileInfo.Name()
			if strings.HasPrefix(subFolder, consts.RoleGroupPrefix) {
				continue
			}
			schemataFile := filepath.Join(consts.DefaultResctrlRootDir, subFolder, fileSchemata)
			ok, _ := afero.Exists(r.fs, schemataFile)
			if ok {
				result = append(result, subFolder)
			}
		}
	}

	return result, nil
}

func getDefaultCCDPlan(ccds sets.Int) map[int]int {
	result := make(map[int]int)
	for ccd := range ccds {
		result[ccd] = defaultCCDMBValue
	}
	return result
}

func (r *resctrlAllocator) getResetPlan(ccds sets.Int) (*plan.MBPlan, error) {
	plan := plan.MBPlan{
		MBGroups: map[string]plan.GroupCCDPlan{},
	}
	groups, err := r.getResctrlControlGroups()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get reset resctrl plan")
	}

	for _, group := range groups {
		plan.MBGroups[group] = getDefaultCCDPlan(ccds)
	}

	return &plan, nil
}

func (r *resctrlAllocator) Reset(ctx context.Context, ccds sets.Int) error {
	resetPlan, err := r.getResetPlan(ccds)
	if err != nil {
		return errors.Wrap(err, "failed to reset resctrl")
	}

	return r.Allocate(ctx, resetPlan)
}

func (r *resctrlAllocator) Allocate(ctx context.Context, plan *plan.MBPlan) error {
	for group, ccdPlan := range plan.MBGroups {
		if err := r.allocateGroupPlan(group, ccdPlan); err != nil {
			return errors.Wrap(err, "failed to allocate mb plan")
		}
	}
	return nil
}

func (r *resctrlAllocator) allocateGroupPlan(group string, ccdPlan plan.GroupCCDPlan) error {
	if strings.HasPrefix(group, consts.RoleGroupPrefix) {
		return nil // the role API is the only writer of this group's bandwidth
	}
	if err := validatePath(group); err != nil {
		return errors.Wrap(err, fmt.Sprintf("invalid group name %q", group))
	}

	return r.rdtManager.ApplyMBA(group, ccdPlanToMBA(ccdPlan))
}

func ccdPlanToMBA(ccdPlan plan.GroupCCDPlan) map[int]int {
	mba := make(map[int]int, len(ccdPlan))
	for ccd, mb := range ccdPlan {
		mba[ccd] = (mb + mbUnitAMD - 1) / mbUnitAMD
	}
	return mba
}

func New() PlanAllocator {
	return &resctrlAllocator{
		fs:         afero.NewOsFs(),
		rdtManager: rdt.NewDefaultManager(),
	}
}
