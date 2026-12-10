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

package nodeparameter

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var parameterTestMu sync.Mutex

func TestDomainSharesParameterInstance(t *testing.T) {
	t.Parallel()
	parameterTestMu.Lock()
	defer parameterTestMu.Unlock()
	m := NewManager()
	require.Same(t, m.Proactiveness(), m.Proactiveness())
}

func TestDomainLifecycleWithoutTarget(t *testing.T) {
	t.Parallel()
	parameterTestMu.Lock()
	defer parameterTestMu.Unlock()
	m := NewManager()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("domain manager did not stop")
	}
}
