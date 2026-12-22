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

package node

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	metaconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
)

func TestRemoteNodeSnapshotObservesLabelChanges(t *testing.T) {
	t.Parallel()
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"scenario": "A"}}}
	client := fake.NewSimpleClientset(n)
	f := NewRemoteNodeFetcher(&global.BaseConfiguration{NodeName: "node-a"}, &metaconfig.NodeConfiguration{}, client.CoreV1().Nodes()).(SnapshotFetcher)
	before := time.Now()
	got, at, err := f.GetNodeSnapshot(context.Background())
	require.NoError(t, err)
	require.Equal(t, "A", got.Labels["scenario"])
	require.False(t, at.Before(before))
	n.Labels["scenario"] = "B"
	_, err = client.CoreV1().Nodes().Update(context.Background(), n, metav1.UpdateOptions{})
	require.NoError(t, err)
	got, newAt, err := f.GetNodeSnapshot(context.Background())
	require.NoError(t, err)
	require.Equal(t, "B", got.Labels["scenario"])
	require.False(t, newAt.Before(at))
	require.NoError(t, client.CoreV1().Nodes().Delete(context.Background(), "node-a", metav1.DeleteOptions{}))
	got, at, err = f.GetNodeSnapshot(context.Background())
	require.Error(t, err)
	require.Nil(t, got)
	require.True(t, at.IsZero())
}
