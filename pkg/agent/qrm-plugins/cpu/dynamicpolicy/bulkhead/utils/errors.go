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
	"errors"
	"fmt"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/utils/topology"
)

// IsTopologyConvergenceDeadline reports whether err wraps one of the topology
// engine's explicit replayable deadline sentinels. A generic context deadline is
// intentionally excluded: it does not prove that topology exhausted its own
// convergence/adjustment budget.
func IsTopologyConvergenceDeadline(err error) bool {
	return errors.Is(err, topology.ErrConvergenceDeadlineExceeded) ||
		errors.Is(err, topology.ErrAdjustmentDeadlineExceeded)
}

// Topology failure codes. They are a bounded enum so a failure can be grouped
// and alerted on regardless of how long the wrapped error text is: the raw
// message is exported as "error_message", which the metrics layer truncates at
// MaxTagLength, so it cannot serve as a grouping key.
const (
	TopologyFailureCodeNone             = "none"
	TopologyFailureCodeDeadlineExceeded = "deadline_exceeded"
	TopologyFailureCodeReplanExceeded   = "replan_budget_exceeded"
	TopologyFailureCodeWriteExceeded    = "write_budget_exceeded"
	TopologyFailureCodePlanStale        = "plan_stale"
	TopologyFailureCodeOther            = "other"
)

// ClassifyTopologyFailure maps a topology-engine error to a stable code plus a
// bounded detail string holding only mechanism numbers.
func ClassifyTopologyFailure(err error) (string, string) {
	if err == nil {
		return TopologyFailureCodeNone, ""
	}
	code := TopologyFailureCodeOther
	switch {
	case errors.Is(err, topology.ErrAdjustmentDeadlineExceeded):
		code = TopologyFailureCodeDeadlineExceeded
	case errors.Is(err, topology.ErrAdjustmentReplanBudgetExceeded):
		code = TopologyFailureCodeReplanExceeded
	case errors.Is(err, topology.ErrAdjustmentWriteBudgetExceeded):
		code = TopologyFailureCodeWriteExceeded
	case errors.Is(err, topology.ErrCoordinatorPlanStale):
		code = TopologyFailureCodePlanStale
	}
	return code, TopologyFailureDetail(err)
}

// TopologyFailureDetail reports the mechanism numbers of a topology failure and
// returns an empty string when the error carries none. Callers must keep this
// short enough for a metrics tag; it never includes free-form error text.
func TopologyFailureDetail(err error) string {
	var budgetErr *topology.AdjustmentBudgetExceededError
	if errors.As(err, &budgetErr) {
		// elapsed versus budget separates "one attempt consumed the whole
		// window" (replans=0) from "many attempts churned" (replans=max).
		return fmt.Sprintf("replans=%d/%d elapsed=%s budget=%s physical_writes=%d",
			budgetErr.Replans, budgetErr.MaxReplans,
			budgetErr.Elapsed.Round(time.Millisecond),
			budgetErr.Budget.Round(time.Millisecond),
			budgetErr.PhysicalWrites)
	}
	var stale *topology.PlanStaleError
	if errors.As(err, &stale) {
		return fmt.Sprintf("rel=%s resource=%s current=%s target=%s",
			stale.Rel, stale.Resource, stale.Current, stale.Target)
	}
	return ""
}
