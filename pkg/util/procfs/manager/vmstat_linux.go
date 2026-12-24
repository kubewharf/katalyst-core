//go:build linux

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

package manager

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	VMStatPath           = "/proc/vmstat"
	vmstatKswapdStealKey = "pgsteal_kswapd"
	vmstatPgscanKswapd   = "pgscan_kswapd"
	vmstatPgscanDirect   = "pgscan_direct"
	vmstatPgstealDirect  = "pgsteal_direct"
)

// VMStatMemoryReclaimCounters holds cumulative memory reclaim counters from /proc/vmstat.
type VMStatMemoryReclaimCounters struct {
	PgscanKswapd  uint64
	PgscanDirect  uint64
	PgstealKswapd uint64
	PgstealDirect uint64
}

func GetKswapdStealCounter() (uint64, error) {
	return getKswapdStealCounter(VMStatPath)
}

func GetMemoryReclaimCounters() (VMStatMemoryReclaimCounters, error) {
	return getMemoryReclaimCounters(VMStatPath)
}

func readVMStatFile(path string) ([]byte, error) {
	data, err := ReadFileNoStat(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	// ReadFileNoStat is bounded; never accept a potentially truncated snapshot.
	if len(data) >= 1024*1024 {
		return nil, fmt.Errorf("%s exceeds read limit", path)
	}
	return data, nil
}

func getKswapdStealCounter(path string) (uint64, error) {
	data, err := readVMStatFile(path)
	if err != nil {
		return 0, err
	}
	return parseKswapdStealCounter(data)
}

func getMemoryReclaimCounters(path string) (VMStatMemoryReclaimCounters, error) {
	data, err := readVMStatFile(path)
	if err != nil {
		return VMStatMemoryReclaimCounters{}, err
	}
	return parseMemoryReclaimCounters(data)
}

func parseMemoryReclaimCounters(data []byte) (VMStatMemoryReclaimCounters, error) {
	var counters VMStatMemoryReclaimCounters
	seen := make(map[string]bool, 4)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := fields[0]
		var dst *uint64
		switch key {
		case vmstatPgscanKswapd:
			dst = &counters.PgscanKswapd
		case vmstatPgscanDirect:
			dst = &counters.PgscanDirect
		case vmstatKswapdStealKey:
			dst = &counters.PgstealKswapd
		case vmstatPgstealDirect:
			dst = &counters.PgstealDirect
		default:
			continue
		}
		if seen[key] || len(fields) != 2 {
			return VMStatMemoryReclaimCounters{}, fmt.Errorf("duplicate or malformed vmstat %s", key)
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return VMStatMemoryReclaimCounters{}, fmt.Errorf("parse vmstat %s: %w", key, err)
		}
		*dst = value
		seen[key] = true
	}
	for _, key := range []string{vmstatPgscanKswapd, vmstatPgscanDirect, vmstatKswapdStealKey, vmstatPgstealDirect} {
		if !seen[key] {
			return VMStatMemoryReclaimCounters{}, fmt.Errorf("missing vmstat %s", key)
		}
	}
	return counters, nil
}

func parseKswapdStealCounter(data []byte) (uint64, error) {
	var value uint64
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != vmstatKswapdStealKey {
			continue
		}
		if found || len(fields) != 2 {
			return 0, fmt.Errorf("duplicate or malformed vmstat %s", vmstatKswapdStealKey)
		}
		var err error
		value, err = strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse vmstat %s: %w", vmstatKswapdStealKey, err)
		}
		found = true
	}
	if !found {
		return 0, fmt.Errorf("missing vmstat %s", vmstatKswapdStealKey)
	}
	return value, nil
}
