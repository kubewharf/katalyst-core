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

package utils

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/utils/topology"
)

func TestIsTopologyConvergenceDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil"},
		{name: "convergence", err: fmt.Errorf("wrapped: %w", topology.ErrConvergenceDeadlineExceeded), want: true},
		{name: "adjustment", err: fmt.Errorf("wrapped: %w", topology.ErrAdjustmentDeadlineExceeded), want: true},
		{name: "generic context", err: context.DeadlineExceeded},
		{name: "similar text only", err: fmt.Errorf("convergence deadline exceeded")},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, IsTopologyConvergenceDeadline(tc.err))
		})
	}
}

func TestClassifyTopologyFailure(t *testing.T) {
	t.Parallel()

	deadline := &topology.AdjustmentBudgetExceededError{
		Replans: 0, MaxReplans: 3, PhysicalWrites: 0, MaxWrites: 64,
		Reason:  topology.ErrAdjustmentDeadlineExceeded,
		Cause:   context.DeadlineExceeded,
		Elapsed: 5e6, Budget: 5e6,
	}
	code, detail := ClassifyTopologyFailure(fmt.Errorf("wrap: %w", deadline))
	require.Equal(t, TopologyFailureCodeDeadlineExceeded, code)
	require.Contains(t, detail, "replans=0/3")
	require.Contains(t, detail, "elapsed=5ms")
	require.Contains(t, detail, "budget=5ms")

	replan := &topology.AdjustmentBudgetExceededError{
		Replans: 3, MaxReplans: 3, PhysicalWrites: 9, MaxWrites: 64,
		Reason: topology.ErrAdjustmentReplanBudgetExceeded,
	}
	code, detail = ClassifyTopologyFailure(replan)
	require.Equal(t, TopologyFailureCodeReplanExceeded, code)
	require.Contains(t, detail, "replans=3/3")
	require.Contains(t, detail, "physical_writes=9")

	stale := &topology.PlanStaleError{Rel: "kubepods/pod-x", Resource: "identity", Current: "absent", Target: "old"}
	code, detail = ClassifyTopologyFailure(stale)
	require.Equal(t, TopologyFailureCodePlanStale, code)
	require.Contains(t, detail, "rel=kubepods/pod-x")
	require.Contains(t, detail, "resource=identity")

	code, detail = ClassifyTopologyFailure(errors.New("unrelated topology text"))
	require.Equal(t, TopologyFailureCodeOther, code)
	require.Empty(t, detail)

	code, detail = ClassifyTopologyFailure(nil)
	require.Equal(t, TopologyFailureCodeNone, code)
	require.Empty(t, detail)
}
