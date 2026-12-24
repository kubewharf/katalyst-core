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

package parameter

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func pointer[T any](v T) *T { return &v }

func TestConfigOverridesAndExpiry(t *testing.T) {
	t.Parallel()
	now := time.Now()
	actual, writes := 25, 0
	m := New(func() (int, error) { return actual, nil }, func(v int) error { writes++; actual = v; return nil }, func() time.Time { return now })
	if err := m.Reconcile(); err != nil || writes != 0 {
		t.Fatalf("unconfigured: %v %d", err, writes)
	}
	if _, err := m.Renew(context.Background(), "a", 0, time.Second); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	if err := m.UpdateBaseline(pointer(20)); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(); err != nil || actual != 20 {
		t.Fatalf("baseline: %v %d", err, actual)
	}
	if _, err := m.Renew(context.Background(), "a", 0, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Renew(context.Background(), "b", 10, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateBaseline(pointer(30)); err != nil || actual != 10 {
		t.Fatalf("config stole lease: %v %d", err, actual)
	}
	now = now.Add(time.Second)
	if err := m.Reconcile(); err != nil || actual != 0 {
		t.Fatalf("previous lease: %v %d", err, actual)
	}
	now = now.Add(9 * time.Second)
	if err := m.Reconcile(); err != nil || actual != 30 {
		t.Fatalf("config target: %v %d", err, actual)
	}
	if err := m.UpdateBaseline(nil); err != nil {
		t.Fatal(err)
	}
	before := writes
	if err := m.Reconcile(); err != nil || actual != 30 || writes != before {
		t.Fatalf("removed target wrote parameter: %v %d", err, actual)
	}
}

func TestRemovingConfigKeepsValidOverride(t *testing.T) {
	t.Parallel()
	now := time.Now()
	actual, writes := 20, 0
	m := New(func() (int, error) { return actual, nil }, func(v int) error { writes++; actual = v; return nil }, func() time.Time { return now })
	if err := m.UpdateBaseline(pointer(20)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Renew(context.Background(), "pod", 0, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateBaseline(nil); err != nil {
		t.Fatal(err)
	}
	actual = 10
	if err := m.Reconcile(); err != nil || actual != 0 {
		t.Fatalf("valid override lost: %v %d", err, actual)
	}
	s, err := m.Get("pod")
	if err != nil || s.State != Active || !s.Configured {
		t.Fatalf("active snapshot: %+v %v", s, err)
	}
	if _, err := m.Renew(context.Background(), "pod", 10, time.Minute); !errors.Is(err, ErrNotReady) {
		t.Fatalf("renewal without baseline: %v", err)
	}
	s, err = m.Get("pod")
	if err != nil || s.Remaining != time.Second || s.Desired != 0 {
		t.Fatalf("rejected renewal changed lease: %+v %v", s, err)
	}
	now = now.Add(time.Second)
	actual = 10
	before := writes
	if err := m.Reconcile(); err != nil || actual != 10 || writes != before {
		t.Fatalf("expired override without target wrote value: %v %d %d", err, actual, writes)
	}
	s, err = m.Get("pod")
	if err != nil || s.State != ObserveOnly || s.Configured || s.Remaining != 0 {
		t.Fatalf("unconfigured snapshot: %+v %v", s, err)
	}
}

func TestUnconfiguredOnlyObserves(t *testing.T) {
	t.Parallel()
	writes := 0
	m := New(func() (int, error) { return 25, nil }, func(int) error { writes++; return nil }, nil)
	_ = m.Reconcile()
	s, err := m.Get("")
	if err != nil || s.Configured || s.State != ObserveOnly {
		t.Fatalf("snapshot: %+v %v", s, err)
	}
	_ = m.UpdateBaseline(nil)
	_ = m.ClearOverrides()
	_ = m.Stop()
	if writes != 0 {
		t.Fatal(writes)
	}
}

func TestConfigValueCopiedAndZeroIsValid(t *testing.T) {
	t.Parallel()
	actual := 0
	m := New(func() (int, error) { return actual, nil }, func(v int) error { actual = v; return nil }, nil)
	v := 10
	if err := m.UpdateBaseline(&v); err != nil {
		t.Fatal(err)
	}
	v = 50
	if err := m.Reconcile(); err != nil || actual != 10 {
		t.Fatalf("config aliased or replaced: %v %d", err, actual)
	}
	if err := m.UpdateBaseline(pointer(0)); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(); err != nil || actual != 0 {
		t.Fatalf("zero target: %v %d", err, actual)
	}
	if err := m.UpdateBaseline(nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(); err != nil || actual != 0 {
		t.Fatalf("removed target: %v %d", err, actual)
	}
}

func TestLongIntervalHasNoBusinessLimit(t *testing.T) {
	t.Parallel()
	actual := 20
	m := New(func() (int, error) { return actual, nil }, func(v int) error { actual = v; return nil }, nil)
	_ = m.UpdateBaseline(pointer(20))
	for _, ttl := range []time.Duration{-1, 0} {
		if _, err := m.Renew(context.Background(), "p", 0, ttl); !errors.Is(err, ErrInterval) {
			t.Fatal(err)
		}
	}
	if _, err := m.Renew(context.Background(), "p", 0, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestReadCrossingExpirySelectsCurrentTarget(t *testing.T) {
	t.Parallel()
	now := time.Now()
	actual := 20
	advance := false
	m := New(func() (int, error) {
		if advance {
			now = now.Add(2 * time.Second)
			advance = false
		}
		return actual, nil
	}, func(v int) error { actual = v; return nil }, func() time.Time { return now })
	_ = m.UpdateBaseline(pointer(20))
	_, _ = m.Renew(context.Background(), "a", 0, time.Second)
	actual = 10
	advance = true
	if err := m.Reconcile(); err != nil || actual != 20 {
		t.Fatalf("expired target: %v %d", err, actual)
	}
}

func TestFailureDoesNotCommitAndConfigRetainsTarget(t *testing.T) {
	t.Parallel()
	actual := 20
	fail := false
	m := New(func() (int, error) { return actual, nil }, func(v int) error {
		if fail {
			return errors.New("broken")
		}
		actual = v
		return nil
	}, nil)
	_ = m.UpdateBaseline(pointer(20))
	_, _ = m.Renew(context.Background(), "a", 0, time.Minute)
	fail = true
	if _, err := m.Renew(context.Background(), "b", 10, time.Hour); err == nil {
		t.Fatal("failed write accepted")
	}
	s, err := m.Get("b")
	if err != nil || s.Remaining != 0 || s.Desired != 0 {
		t.Fatalf("lease: %+v %v", s, err)
	}
	_ = m.ClearOverrides()
	if err := m.UpdateBaseline(pointer(30)); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(); err == nil {
		t.Fatal("failed config write unreported")
	}
	s, _ = m.Get("")
	if s.Desired != 30 {
		t.Fatal(s)
	}
	fail = false
	if err := m.Reconcile(); err != nil || actual != 30 {
		t.Fatalf("retry: %v %d", err, actual)
	}
}

func TestCanceledRenewalAfterLockWaitHasNoIO(t *testing.T) {
	t.Parallel()
	actual := 20
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	reads, writes := 0, 0
	m := New(func() (int, error) {
		reads++
		once.Do(func() { close(entered); <-release })
		return actual, nil
	}, func(v int) error { writes++; actual = v; return nil }, nil)
	_ = m.UpdateBaseline(pointer(20))
	firstDone := make(chan struct{})
	go func() { _, _ = m.Get(""); close(firstDone) }()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := m.Renew(ctx, "pod", 0, time.Minute); result <- err }()
	cancel()
	close(release)
	<-firstDone
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled renewal: %v", err)
	}
	if reads != 1 || writes != 0 || actual != 20 {
		t.Fatalf("canceled renewal performed I/O: reads=%d writes=%d actual=%d", reads, writes, actual)
	}
	s, err := m.Get("pod")
	if err != nil || s.Remaining != 0 {
		t.Fatalf("canceled renewal committed: %+v %v", s, err)
	}
}

func TestCancellationDuringReadDoesNotWriteOverride(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writes := 0
	m := New(func() (int, error) { cancel(); return 20, nil }, func(int) error { writes++; return nil }, nil)
	_ = m.UpdateBaseline(pointer(20))
	if _, err := m.Renew(ctx, "pod", 0, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read result: %v", err)
	}
	if writes != 0 {
		t.Fatalf("override written after cancellation: %d", writes)
	}
	s, err := m.Get("pod")
	if err != nil || s.Remaining != 0 {
		t.Fatalf("canceled read committed lease: %+v %v", s, err)
	}
}

func TestBaselineRegistrationDoesNoIO(t *testing.T) {
	t.Parallel()
	calls := 0
	m := New(func() (int, error) { calls++; return 0, nil }, func(int) error { calls++; return nil }, nil)
	if err := m.UpdateBaseline(pointer(0)); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("configuration registration performed host I/O: %d", calls)
	}
}

func TestBaselineChangeWakesRunner(t *testing.T) {
	t.Parallel()
	var actual int32
	writes := make(chan int, 8)
	m := New(func() (int, error) { return int(atomic.LoadInt32(&actual)), nil }, func(v int) error {
		atomic.StoreInt32(&actual, int32(v))
		writes <- v
		return nil
	}, nil)
	_ = m.UpdateBaseline(pointer(0))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx, nil); close(done) }()
	defer func() { cancel(); <-done }()
	// Baseline updates must wake the runner rather than waiting for the 30s poll.
	_ = m.UpdateBaseline(pointer(30))
	select {
	case value := <-writes:
		if value != 30 {
			t.Fatalf("unexpected first write: %d", value)
		}
	case <-time.After(time.Second):
		t.Fatal("baseline change did not wake runner")
	}
	_ = m.UpdateBaseline(pointer(40))
	select {
	case value := <-writes:
		if value != 40 {
			t.Fatalf("unexpected target write: %d", value)
		}
	case <-time.After(time.Second):
		t.Fatal("baseline change did not wake runner")
	}
}

func TestRunCancelWaitsAndRestores(t *testing.T) {
	t.Parallel()
	actual := int32(20)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	m := New(func() (int, error) { return int(atomic.LoadInt32(&actual)), nil }, func(v int) error {
		if v == 20 {
			once.Do(func() { close(entered) })
			<-release
		}
		atomic.StoreInt32(&actual, int32(v))
		return nil
	}, nil)
	_ = m.UpdateBaseline(pointer(20))
	_, _ = m.Renew(context.Background(), "a", 0, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx, nil); close(done) }()
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { cancel(); releaseWrite(); <-done })
	cancel()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("restore write did not start")
	}
	select {
	case <-done:
		t.Fatal("Run returned before the restore write finished")
	case <-time.After(20 * time.Millisecond):
	}
	releaseWrite()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not finish")
	}
	if value := atomic.LoadInt32(&actual); value != 20 {
		t.Fatal(value)
	}
}

func TestStoppingDoesNotScheduleImmediateReconciliation(t *testing.T) {
	t.Parallel()
	now := time.Now()
	actual := 20
	m := New(func() (int, error) { return actual, nil }, func(v int) error { actual = v; return nil }, func() time.Time { return now })
	_ = m.UpdateBaseline(pointer(20))
	_, _ = m.Renew(context.Background(), "pod", 0, time.Second)
	now = now.Add(time.Second)
	atomic.StoreInt32(&m.stopping, 1)
	if delay := m.nextDelay(); delay <= 0 {
		t.Fatalf("expired lease caused shutdown spin: %v", delay)
	}
	m.state = RestorePending
	if delay := m.nextDelay(); delay <= 0 {
		t.Fatalf("pending restore caused shutdown spin: %v", delay)
	}
}

func TestRunReportsFailedShutdownRestore(t *testing.T) {
	t.Parallel()
	actual := 20
	writeErr := errors.New("restore failed")
	m := New(func() (int, error) { return actual, nil }, func(v int) error {
		if v == 20 {
			return writeErr
		}
		actual = v
		return nil
	}, nil)
	_ = m.UpdateBaseline(pointer(20))
	_, _ = m.Renew(context.Background(), "pod", 0, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var reported error
	m.Run(ctx, func(err error) { reported = err })
	if !errors.Is(reported, writeErr) || actual != 0 {
		t.Fatalf("failed restore must be reported, not declared restored: actual=%d error=%v", actual, reported)
	}
	snapshot, err := m.Get("pod")
	if err != nil || snapshot.Remaining != 0 || snapshot.Desired != 20 || snapshot.State != RestoreFailed {
		t.Fatalf("failed shutdown state: %+v %v", snapshot, err)
	}
}
