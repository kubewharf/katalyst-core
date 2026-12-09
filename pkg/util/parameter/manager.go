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

// Package parameter reconciles one configured value with lease-scoped overrides.
// Authorization, value ranges, configuration sources and host I/O belong to callers.
package parameter

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	Default        = "default"
	Active         = "override_active"
	RestorePending = "restore_pending"
	RestoreFailed  = "restore_failed"
	ObserveOnly    = "observe_only"
	checkPeriod    = 30 * time.Second
)

var (
	ErrInterval     = errors.New("invalid lease interval")
	ErrOwner        = errors.New("empty lease owner")
	ErrStopping     = errors.New("parameter stopping")
	ErrNotReady     = errors.New("parameter not ready")
	ErrVerification = errors.New("parameter readback mismatch")
)

type ReadError struct{ Err error }

func (e *ReadError) Error() string { return fmt.Sprintf("read parameter: %v", e.Err) }
func (e *ReadError) Unwrap() error { return e.Err }

type WriteError struct{ Err error }

func (e *WriteError) Error() string { return fmt.Sprintf("write parameter: %v", e.Err) }
func (e *WriteError) Unwrap() error { return e.Err }

type lease[T comparable] struct {
	value    T
	deadline time.Time
	interval time.Duration
}

// Snapshot describes one read and only the requested owner's lease.
// Active denotes an effective lease, not successful enforcement.
type Snapshot[T comparable] struct {
	Actual, Desired     T
	State               string
	Configured          bool
	Interval, Remaining time.Duration
}

type Manager[T comparable] struct {
	mu       sync.Mutex
	leases   map[string]*list.Element
	order    list.List
	baseline *T
	read     func() (T, error)
	write    func(T) error
	now      func() time.Time
	state    string
	stopping int32
	running  int32
	wake     chan struct{}
}

// New does no I/O. The supplied operations must not call back into the manager.
func New[T comparable](read func() (T, error), write func(T) error, now func() time.Time) *Manager[T] {
	if now == nil {
		now = time.Now
	}
	return &Manager[T]{
		read: read, write: write, now: now,
		leases: make(map[string]*list.Element), state: ObserveOnly, wake: make(chan struct{}, 1),
	}
}

func (m *Manager[T]) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// UpdateBaseline records the optional target beneath valid leases; nil removes it.
// It wakes Run without host I/O or changing leases. A nil return confirms
// registration, not application.
func (m *Manager[T]) UpdateBaseline(target *T) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.stopping) != 0 {
		return ErrStopping
	}
	if (m.baseline == nil && target == nil) || (m.baseline != nil && target != nil && *m.baseline == *target) {
		return nil
	}
	if target == nil {
		m.baseline = nil
	} else {
		v := *target
		m.baseline = &v
	}
	m.notify()
	return nil
}

func (m *Manager[T]) configured() (T, bool) {
	if m.baseline != nil {
		return *m.baseline, true
	}
	var zero T
	return zero, false
}

func (m *Manager[T]) expire(now time.Time) {
	for owner, entry := range m.leases {
		if !now.Before(entry.Value.(lease[T]).deadline) {
			delete(m.leases, owner)
			m.order.Remove(entry)
		}
	}
}

func (m *Manager[T]) desired(now time.Time) (T, bool) {
	for e := m.order.Front(); e != nil; e = e.Next() {
		l := e.Value.(lease[T])
		if now.Before(l.deadline) {
			return l.value, true
		}
	}
	target, _ := m.configured()
	return target, false
}

func (m *Manager[T]) readActual() (T, error) {
	v, err := m.read()
	if err != nil {
		return v, &ReadError{Err: err}
	}
	return v, nil
}

func (m *Manager[T]) writeConfirmed(target T) (T, error) {
	if err := m.write(target); err != nil {
		var zero T
		return zero, &WriteError{Err: err}
	}
	v, err := m.readActual()
	if err == nil && v != target {
		err = ErrVerification
	}
	return v, err
}

// ensureOverride checks a proposed value without publishing its lease.
func (m *Manager[T]) ensureOverride(ctx context.Context, target T) (T, error) {
	v, err := m.readActual()
	if err != nil {
		return v, err
	}
	if err := ctx.Err(); err != nil {
		return v, err
	}
	if v == target {
		return v, nil
	}
	return m.writeConfirmed(target)
}

func (m *Manager[T]) reconcileLocked() error {
	m.expire(m.now())
	actual, err := m.readActual()
	// A read may cross a lease deadline. Select the target after that read.
	target, active := m.desired(m.now())
	if _, configured := m.configured(); !configured && !active {
		m.state = ObserveOnly
		return err
	}
	if err != nil {
		m.state = RestoreFailed
		return err
	}
	if actual != target {
		_, err = m.writeConfirmed(target)
	}
	if err != nil {
		m.state = RestoreFailed
		return err
	}
	next, nextActive := m.desired(m.now())
	if next != target || nextActive != active {
		m.state = RestorePending
		m.notify()
	} else if active {
		m.state = Active
	} else {
		m.state = Default
	}
	return nil
}

// Renew confirms I/O before publishing value, expiry and successful commit order.
// An error never extends a previous lease; compensation reselects the live target.
func (m *Manager[T]) Renew(ctx context.Context, owner string, value T, interval time.Duration) (Snapshot[T], error) {
	if owner == "" {
		return Snapshot[T]{}, ErrOwner
	}
	if interval <= 0 {
		return Snapshot[T]{}, ErrInterval
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.stopping) != 0 {
		return Snapshot[T]{}, ErrStopping
	}
	// Admission may be canceled while waiting for another parameter operation.
	if err := ctx.Err(); err != nil {
		return Snapshot[T]{}, err
	}
	if _, configured := m.configured(); !configured {
		return Snapshot[T]{}, ErrNotReady
	}
	m.expire(m.now())
	if m.state == RestoreFailed || m.state == RestorePending {
		if err := m.reconcileLocked(); err != nil {
			return Snapshot[T]{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Snapshot[T]{}, err
	}
	actual, err := m.ensureOverride(ctx, value)
	if err != nil {
		if err == context.Canceled || err == context.DeadlineExceeded {
			return Snapshot[T]{}, err
		}
		recoveryErr := m.reconcileLocked()
		m.notify()
		if recoveryErr != nil {
			return Snapshot[T]{}, fmt.Errorf("%w; compensation failed: %v", err, recoveryErr)
		}
		return Snapshot[T]{}, err
	}
	// Stop can be requested while an operation is in flight.
	if atomic.LoadInt32(&m.stopping) != 0 {
		m.notify()
		return Snapshot[T]{}, ErrStopping
	}
	now := m.now()
	l := lease[T]{value: value, deadline: now.Add(interval), interval: interval}
	if e := m.leases[owner]; e != nil {
		e.Value = l
		m.order.MoveToFront(e)
	} else {
		m.leases[owner] = m.order.PushFront(l)
	}
	m.state = Active
	m.notify()
	return m.snapshot(owner, actual, now), nil
}

func (m *Manager[T]) snapshot(owner string, actual T, now time.Time) Snapshot[T] {
	target, active := m.desired(now)
	_, configured := m.configured()
	s := Snapshot[T]{Actual: actual, Desired: target, State: m.state, Configured: configured || active}
	if active {
		s.State = Active
	} else if !configured {
		s.State = ObserveOnly
	} else if actual != target {
		if s.State != RestoreFailed {
			s.State = RestorePending
		}
	} else {
		s.State = Default
	}
	if e := m.leases[owner]; e != nil {
		l := e.Value.(lease[T])
		if now.Before(l.deadline) {
			s.Interval, s.Remaining = l.interval, l.deadline.Sub(now)
		}
	}
	return s
}

// Get never renews, expires or reconciles leases.
func (m *Manager[T]) Get(owner string) (Snapshot[T], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	actual, err := m.readActual()
	if err != nil {
		return Snapshot[T]{}, err
	}
	return m.snapshot(owner, actual, m.now()), nil
}

// ClearOverrides belongs to the override producer's shutdown, not manager shutdown.
func (m *Manager[T]) ClearOverrides() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for owner := range m.leases {
		delete(m.leases, owner)
	}
	m.order.Init()
	m.notify()
	if atomic.LoadInt32(&m.stopping) != 0 {
		return nil
	}
	return m.reconcileLocked()
}

func (m *Manager[T]) Reconcile() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if atomic.LoadInt32(&m.stopping) != 0 {
		return nil
	}
	return m.reconcileLocked()
}

func (m *Manager[T]) nextDelay() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Stop owns final reconciliation; retained leases must not spin the runner.
	if atomic.LoadInt32(&m.stopping) != 0 {
		return checkPeriod
	}
	now, delay := m.now(), checkPeriod
	if m.state == RestoreFailed {
		delay = time.Second
	}
	if m.state == RestorePending {
		return 0
	}
	for _, e := range m.leases {
		left := e.Value.(lease[T]).deadline.Sub(now)
		if left < delay {
			delay = left
		}
	}
	if delay < 0 {
		return 0
	}
	return delay
}

// Run has one timer; callers must start it once. Cancellation waits for I/O to end.
func (m *Manager[T]) Run(ctx context.Context, onError func(error)) {
	if !atomic.CompareAndSwapInt32(&m.running, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&m.running, 0)
	reconcile := func() {
		if err := m.Reconcile(); err != nil && onError != nil {
			onError(err)
		}
	}
	reconcile()
	timer := time.NewTimer(m.nextDelay())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := m.Stop(); err != nil && onError != nil {
				onError(err)
			}
			return
		case <-m.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		if ctx.Err() != nil {
			if err := m.Stop(); err != nil && onError != nil {
				onError(err)
			}
			return
		}
		reconcile()
		timer.Reset(m.nextDelay())
	}
}

// Stop waits for final I/O and reports failure; it cannot guarantee restoration
// when the host operation fails or blocks. It must finish before handing off ownership.
func (m *Manager[T]) Stop() error {
	atomic.StoreInt32(&m.stopping, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	for owner := range m.leases {
		delete(m.leases, owner)
	}
	m.order.Init()
	return m.reconcileLocked()
}
