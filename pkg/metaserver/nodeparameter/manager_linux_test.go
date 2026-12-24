//go:build linux
// +build linux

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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	procfs "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"
)

func TestDomainConfigAndOverrideShareOneParameter(t *testing.T) {
	t.Parallel()
	parameterTestMu.Lock()
	defer parameterTestMu.Unlock()
	path := filepath.Join(t.TempDir(), "proactiveness")
	require.NoError(t, os.WriteFile(path, []byte("20\n"), 0o600))
	previous := procfs.VMCompactionProactivenessPath
	procfs.VMCompactionProactivenessPath = path
	defer func() { procfs.VMCompactionProactivenessPath = previous }()
	m := NewManager()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() { m.Run(ctx); close(done) }()
	publish := func(value *int64) { require.NoError(t, m.Proactiveness().UpdateBaseline(value)) }
	target := int64(30)
	publish(&target)
	_, err := m.Proactiveness().Renew(context.Background(), "pod", 0, time.Minute)
	require.NoError(t, err)
	target = 40
	publish(&target)
	snapshot, err := m.Proactiveness().Get("pod")
	require.NoError(t, err)
	require.Zero(t, snapshot.Actual)
	require.Zero(t, snapshot.Desired)
	require.NoError(t, m.Proactiveness().ClearOverrides())
	snapshot, err = m.Proactiveness().Get("pod")
	require.NoError(t, err)
	require.Equal(t, int32(40), snapshot.Actual)
	require.Equal(t, int32(40), snapshot.Desired)
	publish(nil)
	snapshot, err = m.Proactiveness().Get("pod")
	require.NoError(t, err)
	require.Equal(t, int32(40), snapshot.Actual, "missing baseline must preserve the host value")
	require.False(t, snapshot.Configured)
	_, err = m.Proactiveness().Renew(context.Background(), "pod", 0, time.Minute)
	require.Error(t, err)
}
