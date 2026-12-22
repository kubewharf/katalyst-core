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

package eviction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSystemEvictionPolicyParse(t *testing.T) {
	t.Parallel()
	psi, kswapd := SystemEvictionTriggerWorkloadMemPSI, SystemEvictionTriggerSystemKswapdSteal
	tests := []struct {
		name   string
		expr   string
		source []string
		hits   map[string]bool
		want   bool
	}{
		{"default", DefaultSystemEvictionPolicy, []string{psi}, map[string]bool{psi: true}, true},
		{"and both hit", psi + " && " + kswapd, []string{psi, kswapd}, map[string]bool{psi: true, kswapd: true}, true},
		{"and one hit", psi + " && " + kswapd, []string{psi, kswapd}, map[string]bool{psi: true}, false},
		{"and with one side missing", psi + " && " + kswapd, []string{psi, kswapd}, map[string]bool{kswapd: true}, false},
		{"or one hit", psi + " || " + kswapd, []string{psi, kswapd}, map[string]bool{kswapd: true}, true},
		{"and binds tighter than or", psi + " || " + kswapd + " && " + psi, []string{psi, kswapd}, map[string]bool{kswapd: true}, false},
		{"parentheses regroup", "(" + psi + " || " + kswapd + ") && " + kswapd, []string{psi, kswapd}, map[string]bool{kswapd: true}, true},
		{"two-way and then or", "(" + psi + " && " + kswapd + ") || " + kswapd, []string{psi, kswapd}, map[string]bool{kswapd: true}, true},
		{"disabled", SystemEvictionPolicyDisabled, nil, map[string]bool{psi: true}, false},
		{"disabled inside and", psi + " && " + SystemEvictionPolicyDisabled, []string{psi}, map[string]bool{psi: true}, false},
		{"whitespace and tabs", "( " + psi + "&&\n" + kswapd + " )", []string{psi, kswapd}, map[string]bool{psi: true, kswapd: true}, true},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := ParseSystemEvictionPolicy(tc.expr)
			require.NoError(t, err)
			require.Equal(t, tc.want, expr.Matches(func(source string) bool { return tc.hits[source] }), tc.name)
			if len(tc.source) == 0 {
				require.Empty(t, expr.Sources())
			} else {
				require.Equal(t, tc.source, expr.Sources())
			}
		})
	}
}

func TestHostMemoryPSIIsFullPolicyOnly(t *testing.T) {
	t.Parallel()
	const host = "host-memory-psi"
	const watermark = "system-watermark"
	expr, err := ParseSystemEvictionPolicy(host + " || " + watermark)
	require.NoError(t, err)
	require.Equal(t, []string{host, watermark}, expr.Sources())
	require.True(t, expr.Matches(func(source string) bool { return source == host }))
	_, err = ParseSystemReclaimedEvictionPolicy(watermark + " || " + host)
	require.Error(t, err)
}

func TestSystemReclaimedEvictionPolicyParse(t *testing.T) {
	t.Parallel()
	psi, watermark, kswapd := SystemEvictionTriggerWorkloadMemPSI, SystemEvictionTriggerSystemWatermark, SystemEvictionTriggerSystemKswapdSteal
	require.Equal(t, psi+" || "+watermark, DefaultSystemReclaimedEvictionPolicy)
	tests := []struct {
		name    string
		text    string
		sources []string
	}{
		{"default", DefaultSystemReclaimedEvictionPolicy, []string{psi, watermark}},
		{"watermark", watermark, []string{watermark}},
		{"and", psi + " && " + watermark, []string{psi, watermark}},
		{"precedence", psi + " || " + watermark + " && " + kswapd, []string{psi, watermark, kswapd}},
		{"parentheses", "(" + psi + " || " + watermark + ") && " + kswapd, []string{psi, watermark, kswapd}},
		{"whitespace", "\t(\n" + watermark + " || " + kswapd + ")\r && " + psi, []string{watermark, kswapd, psi}},
		{"deduplicate", watermark + " || (" + psi + " && " + watermark + ") || " + kswapd, []string{watermark, psi, kswapd}},
		{"disabled", "disabled", nil},
		{"syntactic sources", "disabled && " + watermark, []string{watermark}},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := ParseSystemReclaimedEvictionPolicy(tc.text)
			require.NoError(t, err)
			if len(tc.sources) == 0 {
				require.Empty(t, expr.Sources())
			} else {
				require.Equal(t, tc.sources, expr.Sources())
			}
			for mask := 0; mask < 8; mask++ {
				p, w, k := mask&1 != 0, mask&2 != 0, mask&4 != 0
				want := false
				switch tc.name {
				case "default":
					want = p || w
				case "watermark":
					want = w
				case "and":
					want = p && w
				case "precedence":
					want = p || w && k
				case "parentheses":
					want = (p || w) && k
				case "whitespace":
					want = (w || k) && p
				case "deduplicate":
					want = w || p && w || k
				}
				require.Equal(t, want, expr.Matches(func(source string) bool {
					return map[string]bool{psi: p, watermark: w, kswapd: k}[source]
				}), "mask %d", mask)
			}
			require.False(t, expr.Matches(nil))
			sources := expr.Sources()
			if len(sources) > 0 {
				sources[0] = "mutated"
				require.Equal(t, tc.sources, expr.Sources())
			}
		})
	}
}

func TestSystemPolicyParserSharedGrammarAndLimits(t *testing.T) {
	t.Parallel()
	psi := SystemEvictionTriggerWorkloadMemPSI
	for _, text := range []string{
		"", " \t\n\r", psi + " &&", "&& " + psi, "(" + psi, psi + ")",
		psi + " && && system-kswapd-steal", "unknown", psi + " & disabled",
		psi + " | disabled", "!" + psi, psi + " disabled", "()",
		strings.Repeat("(", systemEvictionPolicyMaxDepth+1) + psi + strings.Repeat(")", systemEvictionPolicyMaxDepth+1),
		psi + strings.Repeat(" ", systemEvictionPolicyMaxLength-len(psi)+1),
	} {
		_, fullErr := ParseSystemEvictionPolicy(text)
		_, reclaimedErr := ParseSystemReclaimedEvictionPolicy(text)
		require.Error(t, fullErr, text)
		require.EqualError(t, reclaimedErr, fullErr.Error(), text)
	}
	for _, text := range []string{
		psi + strings.Repeat(" ", systemEvictionPolicyMaxLength-len(psi)),
		strings.Repeat("(", systemEvictionPolicyMaxDepth) + psi + strings.Repeat(")", systemEvictionPolicyMaxDepth),
		psi + " && system-kswapd-steal || disabled",
	} {
		full, err := ParseSystemEvictionPolicy(text)
		require.NoError(t, err)
		reclaimed, err := ParseSystemReclaimedEvictionPolicy(text)
		require.NoError(t, err)
		require.Equal(t, full.Sources(), reclaimed.Sources())
	}
	for _, text := range []string{"system-watermark", psi + " || system-watermark", "disabled && system-watermark"} {
		full, err := ParseSystemEvictionPolicy(text)
		require.NoError(t, err)
		reclaimed, err := ParseSystemReclaimedEvictionPolicy(text)
		require.NoError(t, err)
		require.Equal(t, full.Sources(), reclaimed.Sources())
		for _, hit := range []bool{false, true} {
			signal := func(string) bool { return hit }
			require.Equal(t, reclaimed.Matches(signal), full.Matches(signal))
		}
	}
	var nilExpr *SystemEvictionPolicyExpr
	require.Nil(t, nilExpr.Sources())
	require.False(t, nilExpr.Matches(func(string) bool { return true }))
}

func TestSystemEvictionPolicyRejectsInvalid(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{
		"",
		"   ",
		"workload-mem-psi &&",
		"&& workload-mem-psi",
		"(workload-mem-psi",
		"workload-mem-psi)",
		"workload-mem-psi && && system-kswapd-steal",
		"workload-mem-psi && system-kswapd-stel",
		"mem-psi",
		"workload-mem-psi & system-kswapd-steal",
		"workload-mem-psi | system-kswapd-steal",
		"!workload-mem-psi",
		"workload-mem-psi system-kswapd-steal",
	} {
		_, err := ParseSystemEvictionPolicy(expr)
		require.Error(t, err, expr)
	}

	// A valid expression inside parentheses must still be accepted.
	_, err := ParseSystemEvictionPolicy("((workload-mem-psi && system-kswapd-steal) || disabled)")
	require.NoError(t, err)

	deep := "workload-mem-psi"
	for i := 0; i < systemEvictionPolicyMaxDepth+2; i++ {
		deep = "(" + deep + ")"
	}
	_, err = ParseSystemEvictionPolicy(deep)
	require.Error(t, err)

	long := "workload-mem-psi"
	for len(long) < systemEvictionPolicyMaxLength+1 {
		long += " || workload-mem-psi"
	}
	_, err = ParseSystemEvictionPolicy(long)
	require.Error(t, err)
}
