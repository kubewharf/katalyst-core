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
)

func GetKswapdStealCounter() (uint64, error) {
	return getKswapdStealCounter(VMStatPath)
}

func getKswapdStealCounter(path string) (uint64, error) {
	data, err := ReadFileNoStat(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	// ReadFileNoStat is bounded; never accept a potentially truncated snapshot.
	if len(data) >= 1024*1024 {
		return 0, fmt.Errorf("%s exceeds read limit", path)
	}
	return parseKswapdStealCounter(data)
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
