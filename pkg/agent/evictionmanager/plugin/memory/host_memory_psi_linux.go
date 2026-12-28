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
	"math"
	"time"

	procfsm "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"
)

func readSystemHostMemoryStall() hostMemoryStallSample {
	started := time.Now()
	psi, err := procfsm.GetPSIStatsForResource("memory")
	if err != nil || psi.Full == nil {
		return hostMemoryStallSample{}
	}
	mem, err := procfsm.GetMemInfo()
	if err != nil || mem.MemFree == nil || mem.MemAvailable == nil || mem.MemTotal == nil ||
		*mem.MemTotal > math.MaxUint64/1024 || *mem.MemFree > *mem.MemTotal || *mem.MemAvailable > *mem.MemTotal {
		return hostMemoryStallSample{}
	}
	reclaim, err := procfsm.GetMemoryReclaimCounters()
	if err != nil {
		return hostMemoryStallSample{}
	}
	return hostMemoryStallSample{
		at:           started,
		fullTotalUS:  psi.Full.Total,
		freeBytes:    *mem.MemFree * 1024,
		availBytes:   *mem.MemAvailable * 1024,
		totalBytes:   *mem.MemTotal * 1024,
		pgscanDirect: reclaim.PgscanDirect,
	}
}
