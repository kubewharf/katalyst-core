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
	"sort"
	"strconv"
	"strings"
)

type mpamSchemata struct{}

// Parse reads the MPAM percentage controls. L3_MAX and MB may have different
// domain IDs. Ignore unrelated lines such as the L3 cache bit mask.
func (mpamSchemata) Parse(text string) (Group, error) {
	var g Group
	for _, line := range strings.Split(text, "\n") {
		key, list, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || (key != "L3_MAX" && key != "MB") {
			continue
		}
		if (key == "MB" && g.MB != nil) || (key == "L3_MAX" && g.L3Max != nil) {
			return Group{}, ErrUnsupported
		}
		vals := make(map[int]int)
		for _, pair := range strings.Split(strings.TrimSuffix(list, ";"), ";") {
			id, val, ok := strings.Cut(pair, "=")
			d, e1 := strconv.Atoi(strings.TrimSpace(id))
			v, e2 := strconv.Atoi(strings.TrimSpace(val))
			_, duplicate := vals[d]
			if !ok || e1 != nil || e2 != nil || d < 0 || v < 0 || v > 100 || duplicate {
				return Group{}, ErrUnsupported
			}
			vals[d] = v
		}
		if key == "MB" {
			g.MB = vals
		} else {
			g.L3Max = vals
		}
	}
	if len(g.L3Max) == 0 || len(g.MB) == 0 {
		return Group{}, ErrUnsupported
	}
	return g, nil
}

func (mpamSchemata) Validate(settings SchemaGroup) error {
	if settings.L3MaxPercent < 1 || settings.L3MaxPercent > 100 ||
		settings.MBPercent < 1 || settings.MBPercent > 100 {
		return ErrInvalid
	}
	return nil
}

func (mpamSchemata) Build(root Group, settings SchemaGroup) Group {
	return Group{
		Role:  settings.Role,
		L3Max: percentFor(root.L3Max, settings.L3MaxPercent),
		MB:    percentFor(root.MB, settings.MBPercent),
	}
}

func (mpamSchemata) Format(g Group) string {
	return schemaLine("L3_MAX", g.L3Max) + "\n" + schemaLine("MB", g.MB)
}

// schemaLine formats one kernel resource line in domain ID order, e.g. "MB:1=45;2=45".
func schemaLine(key string, values map[int]int) string {
	ids := make([]int, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	pairs := make([]string, 0, len(ids))
	for _, id := range ids {
		pairs = append(pairs, fmt.Sprintf("%d=%d", id, values[id]))
	}
	return key + ":" + strings.Join(pairs, ";")
}

// percentFor assigns the same limit to every domain reported for one resource.
func percentFor(domains map[int]int, n int) map[int]int {
	out := make(map[int]int, len(domains))
	for id := range domains {
		out[id] = n
	}
	return out
}
