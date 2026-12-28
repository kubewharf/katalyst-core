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

package memory

import (
	"fmt"
	"math"
	"time"

	procfsm "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"
)

func readSystemWorkloadHostMemory() (workloadHostMemorySample, error) {
	at := time.Now()
	mem, err := procfsm.GetMemInfo()
	if err != nil {
		return workloadHostMemorySample{}, fmt.Errorf("read meminfo: %w", err)
	}
	if mem.MemAvailable == nil || mem.MemTotal == nil || *mem.MemTotal == 0 ||
		*mem.MemTotal > math.MaxUint64/1024 || *mem.MemAvailable > *mem.MemTotal {
		return workloadHostMemorySample{}, fmt.Errorf("invalid meminfo MemAvailable/MemTotal")
	}
	reclaim, err := procfsm.GetMemoryReclaimCounters()
	if err != nil {
		return workloadHostMemorySample{}, fmt.Errorf("read vmstat reclaim counters: %w", err)
	}
	return workloadHostMemorySample{
		at:           at,
		availBytes:   *mem.MemAvailable * 1024,
		totalBytes:   *mem.MemTotal * 1024,
		pgscanKswapd: reclaim.PgscanKswapd,
		pgscanDirect: reclaim.PgscanDirect,
	}, nil
}
