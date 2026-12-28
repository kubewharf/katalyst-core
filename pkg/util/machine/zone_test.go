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

package machine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalZoneUsesNodeSlabPagesOnce(t *testing.T) {
	const data = `Node 0, zone      DMA
  per-node stats
      nr_slab_reclaimable 27
  pages free     9
        min      1
        low      2
      nr_free_pages 9
Node 0, zone   Normal
  pages free     0
        min      5
        low      10
      nr_zone_inactive_file 30
Node 2, zone   Normal
  per-node stats
      nr_slab_reclaimable 44
  pages free     41
        min      5
        low      10
      nr_free_pages 42
      nr_zone_inactive_file 18
Node 5, zone   Normal
  pages free     invalid
        low      10
`
	infos, err := parseNormalZoneInfo([]byte(data))
	require.NoError(t, err)
	nodes := IndexNormalZoneInfoByNode(infos)
	require.Len(t, nodes, 3)
	require.Equal(t, uint64(27), nodes[0].SlabReclaimable)
	require.Equal(t, uint64(44), nodes[2].SlabReclaimable)
	require.Equal(t, uint64(0), nodes[0].Free)
	require.True(t, nodes[0].FreeValid, "zero free pages is a valid counter")
	require.False(t, nodes[5].FreeValid)
	require.False(t, nodes[5].MinValid)
	require.Equal(t, uint64(42), nodes[2].Free, "keep the existing nr_free_pages reading when both counters are present")
}

func TestNormalZoneLowValidity(t *testing.T) {
	infos, err := parseNormalZoneInfo([]byte("Node 0, zone Normal\n  pages free 0\n  min 0\n  low 0\nNode 1, zone Normal\n  pages free 0\n  min 0\nNode 2, zone Normal\n  pages free 0\n  low invalid\n"))
	require.NoError(t, err)
	nodes := IndexNormalZoneInfoByNode(infos)
	require.True(t, nodes[0].LowValid, "parsed zero is a valid raw watermark")
	require.True(t, nodes[0].MinValid)
	require.False(t, nodes[1].LowValid, "missing low")
	require.False(t, nodes[2].LowValid, "malformed low")
}
