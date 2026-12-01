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
	"time"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// numaZoneSample is one immutable read of a NUMA node's Normal zone. Values are
// in pages, matching /proc/zoneinfo.
type numaZoneSample struct {
	Free uint64
	Min  uint64
	// MinValid preserves whether Min was parsed successfully, including zero.
	MinValid        bool
	Low             uint64
	FileInactive    uint64
	SlabReclaimable uint64
}

// numaZoneSnapshot is published by the sampler and never mutated afterwards.
type numaZoneSnapshot struct {
	sampledAt time.Time
	ok        bool
	samples   map[int]numaZoneSample
}

// sampleNumaZoneInfo reads /proc/zoneinfo once and publishes a new snapshot.
// Only the sampler performs this I/O in steady state; the decision path reuses
// the published snapshot so a burst can be observed between two sync rounds.
func (n *NumaMemoryPressurePlugin) sampleNumaZoneInfo() {
	infos := machine.GetNormalZoneInfo(hostZoneInfoFile)
	byNode := machine.IndexNormalZoneInfoByNode(infos)

	samples := make(map[int]numaZoneSample, len(byNode))
	for numaID, info := range byNode {
		if !info.FreeValid {
			continue
		}
		samples[numaID] = numaZoneSample{
			Free:            info.Free,
			Min:             info.Min,
			MinValid:        info.MinValid,
			Low:             info.Low,
			FileInactive:    info.FileInactive,
			SlabReclaimable: info.SlabReclaimable,
		}
	}

	n.snapshotMutex.Lock()
	n.snapshot = &numaZoneSnapshot{sampledAt: time.Now(), ok: len(samples) > 0, samples: samples}
	n.snapshotMutex.Unlock()
}

// currentNumaSamples returns the newest samples, sampling synchronously when no
// fresh snapshot is available.
func (n *NumaMemoryPressurePlugin) currentNumaSamples() map[int]numaZoneSample {
	n.snapshotMutex.RLock()
	snapshot := n.snapshot
	n.snapshotMutex.RUnlock()

	if snapshot != nil && snapshot.ok && time.Since(snapshot.sampledAt) < 2*n.samplePeriod() {
		return snapshot.samples
	}

	n.sampleNumaZoneInfo()

	n.snapshotMutex.RLock()
	defer n.snapshotMutex.RUnlock()
	return n.snapshot.samples
}

// samplePeriod returns the sampling period the sampler should use next. The fast
// period applies while any NUMA node is reported as under pressure.
func (n *NumaMemoryPressurePlugin) samplePeriod() time.Duration {
	conf := n.dynamicConfig.GetDynamicConfiguration()
	normal := conf.NumaSafeAvailableNormalSamplePeriod
	fast := conf.NumaSafeAvailableFastSamplePeriod

	n.pressureMutex.RLock()
	underPressure := n.isUnderNumaPressure
	n.pressureMutex.RUnlock()

	if underPressure && fast > 0 {
		return fast
	}
	if normal > 0 {
		return normal
	}
	return time.Second
}

// runNumaSampler samples zoneinfo continuously until the plugin is stopped.
func (n *NumaMemoryPressurePlugin) runNumaSampler() {
	for {
		if n.IsStopped() {
			return
		}

		n.sampleNumaZoneInfo()
		time.Sleep(n.samplePeriod())
	}
}

// setUnderPressure records whether any NUMA node is currently under pressure.
func (n *NumaMemoryPressurePlugin) setUnderPressure(underPressure bool) {
	n.pressureMutex.Lock()
	defer n.pressureMutex.Unlock()
	n.isUnderNumaPressure = underPressure
}
