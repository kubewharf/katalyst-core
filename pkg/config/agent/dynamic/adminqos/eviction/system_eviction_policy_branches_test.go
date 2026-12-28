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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSystemEvictionPolicyTopLevelBranches(t *testing.T) {
	t.Parallel()
	psi, watermark, kswapd := SystemEvictionTriggerWorkloadMemPSI, SystemEvictionTriggerSystemWatermark, SystemEvictionTriggerSystemKswapdSteal
	for _, test := range []struct {
		name string
		text string
		want []string
	}{
		{"OR branches", psi + " || (" + watermark + " && " + kswapd + ")", []string{psi, watermark + "&&" + kswapd}},
		{"nested OR stays inside AND", "(" + psi + " || " + watermark + ") && " + kswapd, []string{"(" + psi + "||" + watermark + ")&&" + kswapd}},
		{"whitespace and redundant parentheses", "\t(( " + watermark + " ))\n&& ( " + kswapd + " )\r", []string{watermark + "&&" + kswapd}},
		{"grouped top-level OR", psi + " || (" + watermark + " || " + kswapd + ")", []string{psi, watermark, kswapd}},
		{"disabled", "disabled", []string{"disabled"}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			expr, err := ParseSystemEvictionPolicy(test.text)
			require.NoError(t, err)
			branches := expr.TopLevelBranches()
			names := make([]string, 0, len(branches))
			for _, branch := range branches {
				names = append(names, branch.String())
			}
			require.Equal(t, test.want, names)
			// All branch results together must preserve the original decision.
			for mask := 0; mask < 8; mask++ {
				hit := func(source string) bool {
					return map[string]bool{psi: mask&1 != 0, watermark: mask&2 != 0, kswapd: mask&4 != 0}[source]
				}
				matched := false
				for _, branch := range branches {
					if branch.Matches(hit) {
						matched = true
					}
				}
				require.Equal(t, expr.Matches(hit), matched)
			}
			branches[0] = nil
			require.NotNil(t, expr.TopLevelBranches()[0], "returned slice must not mutate the expression")
		})
	}
	var empty *SystemEvictionPolicyExpr
	require.Empty(t, empty.TopLevelBranches())
	require.Empty(t, empty.String())
}
