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
	"context"
	"sync"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

type numaZoneSampler struct {
	readMutex      sync.Mutex
	snapshotMutex  sync.RWMutex
	latestSnapshot *numaZoneSnapshot
	reader         func() []machine.NormalZoneInfo
}

func (s *numaZoneSampler) latest() *numaZoneSnapshot {
	s.snapshotMutex.RLock()
	defer s.snapshotMutex.RUnlock()
	return s.latestSnapshot
}

func (s *numaZoneSampler) clear() {
	s.snapshotMutex.Lock()
	defer s.snapshotMutex.Unlock()
	s.latestSnapshot = nil
}

// Values are pages, matching the Normal zone in /proc/zoneinfo. Validity bits
// distinguish a parsed zero watermark from an unavailable value.
type numaZoneSample struct {
	Free            uint64
	Min             uint64
	MinValid        bool
	Low             uint64
	LowValid        bool
	FileInactive    uint64
	SlabReclaimable uint64
}

// Samples are immutable after publication. They are inputs to ThresholdMet,
// not live authorization for an already finalized eviction plan.
type numaZoneSnapshot struct {
	startedAt time.Time
	ok        bool
	samples   map[int]numaZoneSample
}

func (s *numaZoneSnapshot) fresh(period time.Duration) bool {
	return s != nil && s.ok && s.withinWindow(period)
}

func (s *numaZoneSnapshot) withinWindow(period time.Duration) bool {
	// Age from read start: completing a slow read must not make old input fresh.
	return s != nil && !s.startedAt.IsZero() && time.Since(s.startedAt) < 2*period
}

// Background sampling and synchronous cache refresh share the complete read /
// publish lock, so a slow earlier read cannot overwrite a newer publication.
func (s *numaZoneSampler) read(ctx context.Context) {
	s.readMutex.Lock()
	defer s.readMutex.Unlock()
	if ctx.Err() != nil {
		return
	}
	startedAt := time.Now()
	reader := s.reader
	if reader == nil {
		reader = func() []machine.NormalZoneInfo { return machine.GetNormalZoneInfo(hostZoneInfoFile) }
	}
	byNode := machine.IndexNormalZoneInfoByNode(reader())
	samples := make(map[int]numaZoneSample, len(byNode))
	for numaID, info := range byNode {
		if !info.FreeValid {
			continue
		}
		samples[numaID] = numaZoneSample{
			Free: info.Free, Min: info.Min, MinValid: info.MinValid,
			Low: info.Low, LowValid: info.LowValid,
			FileInactive: info.FileInactive, SlabReclaimable: info.SlabReclaimable,
		}
	}
	snapshot := &numaZoneSnapshot{startedAt: startedAt, ok: len(samples) > 0, samples: samples}
	s.snapshotMutex.Lock()
	if ctx.Err() == nil {
		s.latestSnapshot = snapshot
	}
	s.snapshotMutex.Unlock()
}

// Requires the plugin Mutex. Counts advance per eviction-manager detection,
// not per background sample; a still-fresh cached sample may serve several rounds.
func (n *NumaMemoryPressurePlugin) currentNumaSnapshot(period time.Duration) *numaZoneSnapshot {
	if snapshot := n.sampler.latest(); snapshot.fresh(period) {
		return snapshot
	}
	ctx := context.Background()
	if n.lifecycle.run != nil {
		ctx = n.lifecycle.run.ctx
	}
	n.sampler.read(ctx)
	if snapshot := n.sampler.latest(); snapshot != nil {
		return snapshot
	}
	return &numaZoneSnapshot{}
}

// Requires the plugin Mutex. Cadence follows the last finalized action set;
// changing cadence does not shorten the lifetime of that round's decisions.
func (n *NumaMemoryPressurePlugin) samplePeriod() time.Duration {
	conf := n.dynamicConfig.GetDynamicConfiguration()
	if n.state.hasAction() && conf.NumaSafeAvailableFastSamplePeriod > 0 {
		return conf.NumaSafeAvailableFastSamplePeriod
	}
	if conf.NumaSafeAvailableNormalSamplePeriod > 0 {
		return conf.NumaSafeAvailableNormalSamplePeriod
	}
	return time.Second
}

func (n *NumaMemoryPressurePlugin) runNumaSampler(ctx context.Context) {
	for ctx.Err() == nil {
		n.Lock()
		enabled := n.dynamicConfig.GetDynamicConfiguration().EnableNumaLevelEviction
		idle := n.state.delegated || !enabled
		period := n.samplePeriod()
		n.Unlock()
		if !idle {
			n.sampler.read(ctx)
		}
		// Detection owns health for the active path, including metrics fallback.
		// An intentionally skipped detector is healthy without a Core driver call.
		// The sampler never clears counts or edits the current round's plan.
		if idle && ctx.Err() == nil {
			_ = general.UpdateHealthzStateByError(n.Name(), nil)
		}
		timer := time.NewTimer(period)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
