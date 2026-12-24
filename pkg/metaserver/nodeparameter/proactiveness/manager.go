/*
Copyright 2022 The Katalyst Authors.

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

package proactiveness

import (
	"context"
	"fmt"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/parameter"
)

// Service selects the newest successfully committed valid lease, then the baseline.
// Renew requires a configured baseline. Configuration sources belong to callers;
// scheduling belongs to the node parameter manager.
type Service interface {
	// UpdateBaseline validates the caller-resolved int64 target before narrowing it.
	// Nil removes it; zero is valid. It wakes Run without host I/O or renewing leases.
	UpdateBaseline(target *int64) error
	Renew(ctx context.Context, owner string, value int32, interval time.Duration) (parameter.Snapshot[int32], error)
	Get(owner string) (parameter.Snapshot[int32], error)
	ClearOverrides() error
}

// Manager adapts one parameter state machine to the kernel proactiveness knob.
type Manager struct {
	manager *parameter.Manager[int32]
}

var _ Service = (*Manager)(nil)

// NewManager does no host I/O; initialization cannot block other node capabilities.
func NewManager() *Manager {
	read, write := hostIO()
	return &Manager{manager: parameter.New[int32](read, write, nil)}
}

// UpdateBaseline records the optional target beneath active leases; nil removes
// it. Run applies the target, so registration does not perform host I/O.
func (m *Manager) UpdateBaseline(target *int64) error {
	if target == nil {
		return m.manager.UpdateBaseline(nil)
	}
	if *target < 0 || *target > 100 {
		return fmt.Errorf("invalid vm.compaction_proactiveness %d", *target)
	}
	value := int32(*target)
	return m.manager.UpdateBaseline(&value)
}

func (m *Manager) Renew(ctx context.Context, owner string, value int32, interval time.Duration) (parameter.Snapshot[int32], error) {
	if value < 0 || value > 100 {
		return parameter.Snapshot[int32]{}, fmt.Errorf("invalid vm.compaction_proactiveness %d", value)
	}
	return m.manager.Renew(ctx, owner, value, interval)
}

func (m *Manager) Get(owner string) (parameter.Snapshot[int32], error) {
	return m.manager.Get(owner)
}

func (m *Manager) ClearOverrides() error { return m.manager.ClearOverrides() }

// Run owns this parameter's timer and waits for its final I/O on cancellation.
// Other parameters must use independent instances, locks and timers.
func (m *Manager) Run(ctx context.Context) {
	m.manager.Run(ctx, func(err error) { general.Errorf("proactiveness reconciliation failed: %v", err) })
}
