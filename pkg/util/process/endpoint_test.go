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

package process

import (
	"sync"
	"testing"
	"time"
)

func TestStopControlResetAndGracePeriod(t *testing.T) {
	t.Parallel()
	sc := NewStopControl(time.Now().Add(-2 * endpointStopGracePeriod))
	if !sc.IsStopped() || !sc.StopGracePeriodExpired() {
		t.Fatal("old stop must expire its grace period")
	}
	sc.Stop()
	if !sc.IsStopped() || sc.StopGracePeriodExpired() {
		t.Fatal("another Stop must refresh the grace period")
	}
	sc.Reset()
	if sc.IsStopped() || sc.StopGracePeriodExpired() {
		t.Fatal("reset must clear both stopped state and grace period")
	}
	sc.Stop()
	if !sc.IsStopped() {
		t.Fatal("Stop must still work after reset")
	}
}

func TestStopControlConcurrentReset(t *testing.T) {
	t.Parallel()
	sc := NewStopControl(time.Time{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				sc.Stop()
				sc.Reset()
				sc.IsStopped()
				sc.StopGracePeriodExpired()
			}
		}()
	}
	wg.Wait()
	sc.Reset()
	if sc.IsStopped() {
		t.Fatal("final reset must leave the control running")
	}
}
