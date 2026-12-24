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

import "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"

// The plugin Mutex protects driver-owned counts and the latest detection plan.
// Background sampling publishes only zone samples, never decisions or counts.
type numaPressureState struct {
	delegated      bool
	pressureConfig *numaPressureConfig
	pressureCounts map[int]int
	generation     uint64
	plan           numaEvictionPlan
}

// Eviction manager calls ThresholdMet before GetTopEvictionPods in each sync.
// Keep that round's effective configuration and finalized watermarks together;
// subsequent samples or configuration publications belong to the next detection.
type numaEvictionPlan struct {
	config    *eviction.MemoryPressureEvictionConfiguration
	decisions map[int]numaEvictionDecision
}

// Published decisions and their watermarks are immutable during selection.
// NUMA domains are needed only while applying the gate, not after it completes.
type numaEvictionDecision struct {
	action    int
	watermark *numaWatermarkSnapshot
}

// Rebase counts only when local pressure semantics change. Ranking, grace,
// reclaimable credit and sampling cadence do not change the meaning of a count.
type numaPressureConfig struct {
	enabled, domainGate   bool
	full, reclaimed, wait int
}

func numaPressureConfigFor(c *eviction.MemoryPressureEvictionConfiguration) numaPressureConfig {
	reclaimed := c.NumaFreeBelowWatermarkTimesReclaimedThreshold
	if c.NumaSafeAvailableEvictionGateEnabled && c.NumaSafeAvailableConsecutiveTimes > 0 {
		reclaimed = c.NumaSafeAvailableConsecutiveTimes
	}
	return numaPressureConfig{
		c.EnableNumaLevelEviction, c.NumaSafeAvailableEvictionGateEnabled,
		c.NumaFreeBelowWatermarkTimesThreshold, reclaimed, c.NumaFreeConstraintFastEvictionWaitCycle,
	}
}

func (s *numaPressureState) reconcilePressureConfig(c *eviction.MemoryPressureEvictionConfiguration) {
	key := numaPressureConfigFor(c)
	if s.pressureConfig != nil && *s.pressureConfig != key {
		s.clearHistoryAndPlan()
	}
	s.pressureConfig = &key
}

func (s *numaPressureState) clearPlan() {
	s.plan = numaEvictionPlan{decisions: make(map[int]numaEvictionDecision)}
	s.generation++
}

func (s *numaPressureState) clearHistoryAndPlan() {
	s.pressureCounts = make(map[int]int)
	s.clearPlan()
}

func (s *numaPressureState) reset() {
	s.clearHistoryAndPlan()
	s.pressureConfig = nil
}

func (s *numaPressureState) invalidateNuma(numaID int) {
	s.pressureCounts[numaID] = 0
	delete(s.plan.decisions, numaID)
}

func (s *numaPressureState) hasAction() bool {
	for _, decision := range s.plan.decisions {
		if decision.action != actionNoop {
			return true
		}
	}
	return false
}

// Requires Mutex. Stop/delegation invalidate the plan; a hot disable prevents
// selection immediately. GetTop does not rebase counts or re-evaluate the gate.
func (n *NumaMemoryPressurePlugin) canSelectNumaPlan() bool {
	return !n.IsStopped() && !n.state.delegated && n.state.plan.config != nil &&
		n.dynamicConfig.GetDynamicConfiguration().EnableNumaLevelEviction
}
