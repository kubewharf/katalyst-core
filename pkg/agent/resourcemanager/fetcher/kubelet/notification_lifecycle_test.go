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

package kubelet

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/util/process"
)

func newNotificationLifecyclePlugin() *kubeletPlugin {
	ctx, cancel := context.WithCancel(context.Background())
	return &kubeletPlugin{
		ctx:         ctx,
		cancel:      cancel,
		notifierCh:  make(chan struct{}, 10),
		StopControl: process.NewStopControl(time.Time{}),
	}
}

func TestKubeletReporterNotificationAfterStop(t *testing.T) {
	t.Parallel()
	p := newNotificationLifecyclePlugin()
	p.topologyStatusChangeHandler()
	require.Len(t, p.notifierCh, 1, "live notifications must still be delivered")
	<-p.notifierCh
	p.Stop()
	require.True(t, p.IsStopped())
	require.ErrorIs(t, p.ctx.Err(), context.Canceled)
	require.NotPanics(t, p.topologyStatusChangeHandler, "an in-flight adapter callback may finish after Stop")
	_, open := <-p.notifierCh
	require.False(t, open, "Stop must retain the notifier channel close contract")
}

func TestKubeletReporterRepeatedStop(t *testing.T) {
	t.Parallel()
	p := newNotificationLifecyclePlugin()
	p.Stop()
	require.NotPanics(t, p.Stop)
}

func TestKubeletReporterConcurrentStopAndNotifications(t *testing.T) {
	t.Parallel()
	p := newNotificationLifecyclePlugin()
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for j := 0; j < 32; j++ {
				p.topologyStatusChangeHandler()
			}
		}()
	}
	close(start)
	p.Stop()
	workers.Wait()
	require.NotPanics(t, p.topologyStatusChangeHandler)
}
