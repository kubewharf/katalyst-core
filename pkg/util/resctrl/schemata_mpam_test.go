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

package resctrl

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestMPAMSchemata(t *testing.T) {
	handler, root, err := supportedSchemata.detect("L3:0=fff\n MB:5=100;3=100;\nL3_MAX:2=100;1=100\n")
	require.NoError(t, err)
	settings := SchemaGroup{Role: "group0", L3MaxPercent: 1, MBPercent: 100}
	require.NoError(t, handler.Validate(settings))
	group := handler.Build(root, settings)
	require.Equal(t, "group0", group.Role)
	require.Equal(t, "L3_MAX:1=1;2=1\nMB:3=100;5=100", handler.Format(group))
	require.Equal(t, "L3_MAX:1=100;2=100\nMB:3=100;5=100", handler.Format(root))

	for _, invalid := range []SchemaGroup{
		{L3MaxPercent: 0, MBPercent: 50}, {L3MaxPercent: 101, MBPercent: 50},
		{L3MaxPercent: 50, MBPercent: 0}, {L3MaxPercent: 50, MBPercent: 101},
	} {
		require.ErrorIs(t, handler.Validate(invalid), ErrInvalid)
	}
}

func TestUnsupportedSchemata(t *testing.T) {
	for _, raw := range []string{
		"L3:0=fff\nMB:0=100", "L3_MAX:0=50", "MB:0=50",
		"L3_MAX:0=10;0=20\nMB:0=100", "L3_MAX:0=50\nMB:0=10\nMB:1=20",
		"L3_MAX:0=fff\nMB:0=100", "L3_MAX:0=50\nMB:0=1024",
	} {
		_, _, err := supportedSchemata.detect(raw)
		require.ErrorIs(t, err, ErrUnsupported, raw)
	}
}

func TestMPAMRollbackRestoresPerDomainValues(t *testing.T) {
	s := fixture(t)
	require.NoError(t, s.EnsurePod("p1"))
	first := filepath.Join(s.root, ownerPrefix("p1")+"group0", "schemata")
	second := filepath.Join(s.root, ownerPrefix("p1")+"group1", "schemata")
	require.NoError(t, os.WriteFile(first, []byte("MB:5=60;3=70\nL3_MAX:2=40;1=50\n"), 0600))
	before, err := s.Get("p1")
	require.NoError(t, err)
	write := s.write
	failure := errors.New("second schemata write failed")
	s.write = func(path, value string) error {
		if path == second && value == "L3_MAX:1=30;2=30\nMB:3=40;5=40" {
			return failure
		}
		return write(path, value)
	}
	_, err = s.SetSchemata("p1", []SchemaGroup{{"group0", 10, 20}, {"group1", 30, 40}}, machine.MustParse("0-15"))
	require.ErrorIs(t, err, failure)
	after, err := s.Get("p1")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestInvalidSchemataRejectedBeforeMountAccess(t *testing.T) {
	s := newTestStore(t)
	s.root = filepath.Join(t.TempDir(), "missing")
	_, err := s.SetSchemata("p1", []SchemaGroup{{"group0", 50, 70}, {"group1", 0, 40}}, machine.MustParse("0-15"))
	require.ErrorIs(t, err, ErrInvalid)
}
