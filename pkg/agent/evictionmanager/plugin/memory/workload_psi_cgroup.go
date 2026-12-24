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

package memory

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type cgroupPSISample struct {
	someTotalUS uint64
	fullTotalUS uint64
}

type cgroupMemoryEventsLocal struct {
	high    uint64
	max     uint64
	oom     uint64
	oomKill uint64
}

type cgroupMemoryUsage struct {
	currentBytes   uint64
	maxBytes       uint64
	highBytes      uint64
	effectiveLimit uint64
	hasLimit       bool
}

type cgroupMemoryStat struct {
	inactiveFile uint64
	pgscan       uint64
}

type cgroupMemorySnapshot struct {
	psi         cgroupPSISample
	eventsLocal cgroupMemoryEventsLocal
	usage       cgroupMemoryUsage
	stat        cgroupMemoryStat
}

func parseCgroupPSIFile(data []byte) (cgroupPSISample, error) {
	var sample cgroupPSISample
	var hasSome, hasFull bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var dst *uint64
		var seen *bool
		switch fields[0] {
		case "some":
			dst, seen = &sample.someTotalUS, &hasSome
		case "full":
			dst, seen = &sample.fullTotalUS, &hasFull
		default:
			continue
		}
		if *seen {
			return cgroupPSISample{}, fmt.Errorf("duplicate PSI %s line", fields[0])
		}
		foundTotal := false
		for _, tok := range fields[1:] {
			if !strings.HasPrefix(tok, "total=") {
				continue
			}
			val, err := strconv.ParseUint(strings.TrimPrefix(tok, "total="), 10, 64)
			if err != nil {
				return cgroupPSISample{}, fmt.Errorf("invalid PSI %s total: %w", fields[0], err)
			}
			*dst = val
			foundTotal = true
			break
		}
		if !foundTotal {
			return cgroupPSISample{}, fmt.Errorf("missing PSI %s total field", fields[0])
		}
		*seen = true
	}
	if !hasSome || !hasFull {
		return cgroupPSISample{}, fmt.Errorf("incomplete memory.pressure (some=%v full=%v)", hasSome, hasFull)
	}
	return sample, nil
}

func readCgroupMemoryPressure(absPath string) (cgroupPSISample, error) {
	data, err := os.ReadFile(filepath.Join(absPath, "memory.pressure"))
	if err != nil {
		return cgroupPSISample{}, err
	}
	return parseCgroupPSIFile(data)
}

func parseCgroupMemoryEventsLocal(data []byte) (cgroupMemoryEventsLocal, error) {
	var ev cgroupMemoryEventsLocal
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return cgroupMemoryEventsLocal{}, fmt.Errorf("malformed memory.events.local line %q", line)
		}
		var dst *uint64
		switch fields[0] {
		case "high":
			dst = &ev.high
		case "max":
			dst = &ev.max
		case "oom":
			dst = &ev.oom
		case "oom_kill":
			dst = &ev.oomKill
		default:
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return cgroupMemoryEventsLocal{}, fmt.Errorf("invalid memory.events.local %s: %w", fields[0], err)
		}
		*dst = val
	}
	return ev, nil
}

// readCgroupMemoryEventsLocal strictly reads memory.events.local and never
// falls back to aggregated memory.events (which mixes child hits into parents).
func readCgroupMemoryEventsLocal(absPath string) (cgroupMemoryEventsLocal, error) {
	data, err := os.ReadFile(filepath.Join(absPath, "memory.events.local"))
	if err != nil {
		return cgroupMemoryEventsLocal{}, err
	}
	return parseCgroupMemoryEventsLocal(data)
}

func readCgroupUintOrMax(absPath, fileName string, optional bool) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(absPath, fileName))
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			return math.MaxUint64, nil
		}
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	if text == "max" {
		return math.MaxUint64, nil
	}
	val, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s value %q: %w", fileName, text, err)
	}
	return val, nil
}

func readCgroupMemoryUsage(absPath string) (cgroupMemoryUsage, error) {
	current, err := readCgroupUintOrMax(absPath, "memory.current", false)
	if err != nil {
		return cgroupMemoryUsage{}, err
	}
	if current == math.MaxUint64 {
		return cgroupMemoryUsage{}, fmt.Errorf("invalid memory.current value \"max\"")
	}
	maxVal, err := readCgroupUintOrMax(absPath, "memory.max", false)
	if err != nil {
		return cgroupMemoryUsage{}, err
	}
	highVal, err := readCgroupUintOrMax(absPath, "memory.high", true)
	if err != nil {
		return cgroupMemoryUsage{}, err
	}
	eff := maxVal
	if highVal < eff {
		eff = highVal
	}
	return cgroupMemoryUsage{
		currentBytes:   current,
		maxBytes:       maxVal,
		highBytes:      highVal,
		effectiveLimit: eff,
		hasLimit:       eff < math.MaxUint64,
	}, nil
}

func parseCgroupMemoryStat(data []byte) (cgroupMemoryStat, error) {
	var st cgroupMemoryStat
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return cgroupMemoryStat{}, fmt.Errorf("malformed memory.stat line %q", line)
		}
		var dst *uint64
		switch fields[0] {
		case "inactive_file":
			dst = &st.inactiveFile
		case "pgscan":
			dst = &st.pgscan
		default:
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return cgroupMemoryStat{}, fmt.Errorf("invalid memory.stat %s: %w", fields[0], err)
		}
		*dst = val
	}
	return st, nil
}

func readCgroupMemoryStat(absPath string) (cgroupMemoryStat, error) {
	data, err := os.ReadFile(filepath.Join(absPath, "memory.stat"))
	if err != nil {
		return cgroupMemoryStat{}, err
	}
	return parseCgroupMemoryStat(data)
}

func readWorkloadRootSnapshot(absPath string) (cgroupMemorySnapshot, error) {
	psi, err := readCgroupMemoryPressure(absPath)
	if err != nil {
		return cgroupMemorySnapshot{}, err
	}
	ev, err := readCgroupMemoryEventsLocal(absPath)
	if err != nil {
		return cgroupMemorySnapshot{}, err
	}
	usage, err := readCgroupMemoryUsage(absPath)
	if err != nil {
		return cgroupMemorySnapshot{}, err
	}
	stat, err := readCgroupMemoryStat(absPath)
	if err != nil {
		return cgroupMemorySnapshot{}, err
	}
	return cgroupMemorySnapshot{
		psi:         psi,
		eventsLocal: ev,
		usage:       usage,
		stat:        stat,
	}, nil
}

func readWorkloadLeafSnapshot(absPath string) (cgroupPSISample, cgroupMemoryEventsLocal, error) {
	psi, err := readCgroupMemoryPressure(absPath)
	if err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, err
	}
	ev, err := readCgroupMemoryEventsLocal(absPath)
	if err != nil {
		return cgroupPSISample{}, cgroupMemoryEventsLocal{}, err
	}
	return psi, ev, nil
}
