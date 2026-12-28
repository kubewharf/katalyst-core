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

package memory

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Monkeypatches and health check names are process-global. Keep their fixtures
// serial inside an isolated copy of the test binary; do not mutate the parent.
var isolatedMemoryTest = flag.Bool("isolated-memory-test", false, "run the isolated memory test fixture")

// Only TestMain writes this before tests start. Parallel helpers own separate files.
var isolatedCoverageDir string

func TestMain(m *testing.M) {
	flag.Parse()
	profile := flag.Lookup("test.coverprofile").Value.String()
	if *isolatedMemoryTest || profile == "" {
		os.Exit(m.Run())
	}
	if output := flag.Lookup("test.outputdir").Value.String(); output != "" && !filepath.IsAbs(profile) {
		profile = filepath.Join(output, profile)
	}
	dir, err := os.MkdirTemp("", "memory-test-coverage-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	isolatedCoverageDir = dir
	if err = flag.Set("test.coverprofile", filepath.Join(dir, "parent.cover")); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if err = mergeIsolatedMemoryCoverage(dir, profile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if err = os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func runIsolatedMemoryTest(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	args := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.v", "-isolated-memory-test"}
	if isolatedCoverageDir != "" {
		profile, err := os.CreateTemp(isolatedCoverageDir, "child-*.cover")
		require.NoError(t, err)
		require.NoError(t, profile.Close())
		args = append(args, "-test.coverprofile="+profile.Name())
	}
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "memory test helper exceeded its timeout: %s", output)
	require.NoError(t, err, "memory test helper failed: %s", output)
}

// Profiles come from this same instrumented binary. Merge counts rather than
// concatenating duplicate blocks, which would distort the coverage denominator.
func mergeIsolatedMemoryCoverage(dir, output string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.cover"))
	if err != nil {
		return err
	}
	mode := ""
	counts := make(map[string]int64)
	for _, name := range files {
		if err := readIsolatedMemoryCoverage(name, &mode, counts); err != nil {
			return err
		}
	}
	if mode == "" {
		return fmt.Errorf("missing memory test coverage")
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var merged strings.Builder
	fmt.Fprintf(&merged, "mode: %s\n", mode)
	for _, key := range keys {
		fmt.Fprintf(&merged, "%s %d\n", key, counts[key])
	}
	return os.WriteFile(output, []byte(merged.String()), 0o600)
}

func readIsolatedMemoryCoverage(name string, mode *string, counts map[string]int64) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return fmt.Errorf("empty coverage profile %s: %v", name, scanner.Err())
	}
	header := scanner.Text()
	if header != "mode: set" && header != "mode: count" && header != "mode: atomic" {
		return fmt.Errorf("invalid coverage header in %s", name)
	}
	current := strings.TrimPrefix(header, "mode: ")
	if *mode != "" && *mode != current {
		return fmt.Errorf("inconsistent coverage modes in %s", name)
	}
	*mode = current
	for scanner.Scan() {
		line := scanner.Text()
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			return fmt.Errorf("invalid coverage block in %s", name)
		}
		count, err := strconv.ParseInt(line[i+1:], 10, 64)
		if err != nil || count < 0 {
			return fmt.Errorf("invalid coverage count in %s", name)
		}
		key := line[:i]
		if current == "set" {
			counts[key] |= count
		} else {
			if count > math.MaxInt64-counts[key] {
				return fmt.Errorf("coverage count overflow in %s", name)
			}
			counts[key] += count
		}
	}
	return scanner.Err()
}

func TestIsolatedMemoryCoverageMerge(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"set", "count", "atomic"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			header := "mode: " + mode + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "parent.cover"), []byte(header+"memory.go:1.1,2.1 1 1\nmemory.go:3.1,4.1 2 0\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "child.cover"), []byte(header+"memory.go:1.1,2.1 1 1\nmemory.go:3.1,4.1 2 1\n"), 0o600))
			output := filepath.Join(t.TempDir(), "merged.cover")
			require.NoError(t, mergeIsolatedMemoryCoverage(dir, output))
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			count := "2"
			if mode == "set" {
				count = "1"
			}
			require.Equal(t, header+"memory.go:1.1,2.1 1 "+count+"\nmemory.go:3.1,4.1 2 1\n", string(data))
		})
	}
}

func TestIsolatedMemoryCoverageRejectsInvalidProfiles(t *testing.T) {
	t.Parallel()
	for _, contents := range []string{"", "mode: invalid\n", "mode: count\nmemory.go:1.1,2.1 1 1\n", "mode: atomic\nbad\n", "mode: atomic\nmemory.go:1.1,2.1 1 -1\n", "mode: atomic\nmemory.go:1.1,2.1 1 9223372036854775807\n"} {
		contents := contents
		t.Run(contents, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "parent.cover"), []byte("mode: atomic\nmemory.go:1.1,2.1 1 1\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "child.cover"), []byte(contents), 0o600))
			require.Error(t, mergeIsolatedMemoryCoverage(dir, filepath.Join(t.TempDir(), "merged.cover")))
		})
	}
}
