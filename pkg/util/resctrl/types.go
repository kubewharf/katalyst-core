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

// Package resctrl manages CPU-based resctrl groups on the host resctrl mount.
package resctrl

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

var (
	ErrInvalid     = errors.New("invalid role configuration")
	ErrConflict    = errors.New("CPU or control group unavailable")
	ErrDenied      = errors.New("CPU outside workload allocation")
	ErrUnsupported = errors.New("required resctrl capability unavailable")
	ErrRollback    = errors.New("failed to restore previous configuration")
	ErrPodNotReady = errors.New("resctrl groups not provisioned for pod")
	validName      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// CPUGroup specifies the desired CPU list for one role, for example "4-7,12".
type CPUGroup struct {
	Role string `json:"role"`
	CPUs string `json:"cpus"`
}

// SchemaGroup specifies one role's cache and memory bandwidth limits as percentages.
type SchemaGroup struct {
	Role         string `json:"role"`
	L3MaxPercent int    `json:"l3_max_percent"`
	MBPercent    int    `json:"mb_percent"`
}

// Group holds a role's CPU list and limits. Each resource map is keyed by the
// domain IDs reported by resctrl, which need not match NUMA indexes.
type Group struct {
	Role  string      `json:"role"`
	CPUs  string      `json:"cpus"`
	L3Max map[int]int `json:"l3_max_percent"`
	MB    map[int]int `json:"mb_percent"`
}

// ParseCPUList parses a nonempty list of CPU IDs and ranges such as "2-5,8".
// It rejects repeated CPUs and bounds the input length and CPU IDs before expanding ranges.
func ParseCPUList(text string) (machine.CPUSet, error) {
	set := machine.NewCPUSet()
	if text == "" || len(text) > 8192 {
		return set, ErrInvalid
	}
	for _, r := range strings.Split(text, ",") {
		lo, hi, multi := strings.Cut(r, "-")
		if !multi {
			hi = lo
		}
		a, err := strconv.ParseUint(lo, 10, 13)
		b, err2 := strconv.ParseUint(hi, 10, 13)
		if err != nil || err2 != nil || a > b {
			return set, ErrInvalid
		}
		for i := int(a); i <= int(b); i++ {
			if set.Contains(i) {
				return set, ErrInvalid
			}
			set.Add(i)
		}
	}
	return set, nil
}

// kernelCPUs parses a cpus_list read from the kernel. Unlike a requested CPU
// list, a newly created group's list can be empty.
func kernelCPUs(s string) (machine.CPUSet, error) {
	if s == "" {
		return machine.NewCPUSet(), nil
	}
	return ParseCPUList(s)
}
