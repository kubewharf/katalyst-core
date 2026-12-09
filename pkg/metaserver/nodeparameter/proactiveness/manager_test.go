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
	"testing"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/util/parameter"
)

func ptr(v int64) *int64 { return &v }

func TestConfigAndLeasePriority(t *testing.T) {
	t.Parallel()
	actual := int32(99)
	shared := parameter.New[int32](func() (int32, error) { return actual, nil }, func(v int32) error { actual = v; return nil }, nil)
	m := &Manager{manager: shared}
	if _, err := m.Renew(context.Background(), "p", 0, time.Minute); err != parameter.ErrNotReady {
		t.Fatalf("unconfigured renewal: %v", err)
	}
	if err := m.UpdateBaseline(ptr(30)); err != nil {
		t.Fatal(err)
	}
	if err := shared.Reconcile(); err != nil || actual != 30 {
		t.Fatalf("target: %v %d", err, actual)
	}
	if _, err := m.Renew(context.Background(), "p", 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateBaseline(ptr(40)); err != nil || actual != 0 {
		t.Fatalf("lease replaced: %v %d", err, actual)
	}
	if err := m.ClearOverrides(); err != nil || actual != 40 {
		t.Fatalf("restore: %v %d", err, actual)
	}
	if err := m.UpdateBaseline(nil); err != nil {
		t.Fatal(err)
	}
	if err := shared.Reconcile(); err != nil || actual != 40 {
		t.Fatalf("removed baseline: %v %d", err, actual)
	}
	if err := m.UpdateBaseline(ptr(0)); err != nil {
		t.Fatal(err)
	}
	if err := shared.Reconcile(); err != nil || actual != 0 {
		t.Fatalf("explicit zero: %v %d", err, actual)
	}
	for _, v := range []int64{0, 100} {
		if err := m.UpdateBaseline(ptr(v)); err != nil {
			t.Fatal(err)
		}
		if err := shared.Reconcile(); err != nil || actual != int32(v) {
			t.Fatalf("boundary target: %v %d", err, actual)
		}
	}
	for _, v := range []int64{-1, 101, 1 << 32, 1 << 40, 1<<63 - 1} {
		if err := m.UpdateBaseline(ptr(v)); err == nil {
			t.Fatal("bad config accepted")
		}
	}
	s, _ := m.Get("")
	if !s.Configured || s.Desired != 100 {
		t.Fatalf("invalid update changed target: %+v", s)
	}
}
