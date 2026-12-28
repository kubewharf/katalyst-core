//go:build linux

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

package manager

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseKswapdStealCounter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, text string
		want       uint64
		invalid    bool
	}{
		{name: "zero", text: "pgsteal_kswapd 0\n"},
		{name: "other fields", text: "pgsteal_direct 99\npgsteal_kswapd 42\n", want: 42},
		{name: "whitespace", text: "\npgsteal_kswapd\t42", want: 42},
		{name: "max", text: "pgsteal_kswapd 18446744073709551615\n", want: math.MaxUint64},
		{name: "missing", text: "pgsteal_direct 42\n", invalid: true},
		{name: "prefix", text: "pgsteal_kswapd_normal 42\n", invalid: true},
		{name: "empty value", text: "pgsteal_kswapd\n", invalid: true},
		{name: "negative", text: "pgsteal_kswapd -1\n", invalid: true},
		{name: "overflow", text: "pgsteal_kswapd 18446744073709551616\n", invalid: true},
		{name: "invalid", text: "pgsteal_kswapd nan\n", invalid: true},
		{name: "extra value", text: "pgsteal_kswapd 42 43\n", invalid: true},
		{name: "duplicate", text: "pgsteal_kswapd 42\npgsteal_kswapd 42\n", invalid: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseKswapdStealCounter([]byte(tt.text))
			if tt.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestGetKswapdStealCounterAtPath(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "vmstat")
	_, err := getKswapdStealCounter(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte("pgsteal_kswapd 42\n"), 0o600))
	got, err := getKswapdStealCounter(path)
	require.NoError(t, err)
	require.Equal(t, uint64(42), got)
	require.NoError(t, os.WriteFile(path, []byte("pgsteal_kswapd 0\n"+strings.Repeat("x", 1024*1024)), 0o600))
	_, err = getKswapdStealCounter(path)
	require.ErrorContains(t, err, "exceeds read limit")
}

func TestParseMemoryReclaimCounters(t *testing.T) {
	t.Parallel()
	valid := "pgscan_kswapd 100\npgscan_direct 25\npgsteal_kswapd 90\npgsteal_direct 20\nother 123\n"
	got, err := parseMemoryReclaimCounters([]byte(valid))
	require.NoError(t, err)
	require.Equal(t, VMStatMemoryReclaimCounters{
		PgscanKswapd:  100,
		PgscanDirect:  25,
		PgstealKswapd: 90,
		PgstealDirect: 20,
	}, got)

	for _, tc := range []struct {
		name, text string
	}{
		{name: "missing pgscan_direct", text: "pgscan_kswapd 1\npgsteal_kswapd 1\npgsteal_direct 1\n"},
		{name: "duplicate key", text: valid + "pgscan_direct 30\n"},
		{name: "malformed line", text: "pgscan_kswapd 1 2\npgscan_direct 1\npgsteal_kswapd 1\npgsteal_direct 1\n"},
		{name: "non-uint", text: "pgscan_kswapd bad\npgscan_direct 1\npgsteal_kswapd 1\npgsteal_direct 1\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseMemoryReclaimCounters([]byte(tc.text))
			require.Error(t, err)
		})
	}
}
