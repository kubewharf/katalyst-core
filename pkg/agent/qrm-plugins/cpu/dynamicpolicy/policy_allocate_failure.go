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

package dynamicpolicy

import (
	"errors"
	"fmt"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead"
)

// Policy-local Allocate failure codes. Bulkhead-owned codes live in the bulkhead
// package so this package never reaches into bulkhead internals.
const (
	allocateFailureCodePendingPostCommit    = "pending_post_commit"
	allocateFailureCodeDefaultShareResidual = "default_share_residual_empty"
)

// errPendingAdvisorPostCommitTarget marks an Allocate that gave up waiting for
// another owner's durable post-commit target. It keeps the historical message
// text so existing log readers are unaffected, while giving the metrics layer
// and callers a stable classification.
var errPendingAdvisorPostCommitTarget = errors.New("pending advisor post-commit target")

// pendingPostCommitBlockedError carries the blocked revision without changing
// the text callers already parse.
type pendingPostCommitBlockedError struct {
	source   string
	revision uint64
	withRev  bool
	err      error
}

func (e *pendingPostCommitBlockedError) Error() string {
	if e.withRev {
		return fmt.Sprintf("%s blocked by %s revision %d: %v", e.source, errPendingAdvisorPostCommitTarget, e.revision, e.err)
	}
	return fmt.Sprintf("%s blocked by %s: %v", e.source, errPendingAdvisorPostCommitTarget, e.err)
}

func (e *pendingPostCommitBlockedError) Is(target error) bool {
	return target == errPendingAdvisorPostCommitTarget
}

func (e *pendingPostCommitBlockedError) As(target interface{}) bool {
	return errors.As(e.err, target)
}

func (e *pendingPostCommitBlockedError) Unwrap() error {
	return e.err
}

// maxAllocateFailureDetail bounds the detail tag so it never reaches the metrics
// truncation limit, which would silently drop the discriminator that matters.
const maxAllocateFailureDetail = 200

// allocateFailureDiagnostics derives a stable code plus a bounded detail string
// from an Allocate failure. Policy-local failures are classified first; anything
// else is delegated to the bulkhead layer.
func allocateFailureDiagnostics(err error) (string, string) {
	if err == nil {
		return bulkhead.AllocateFailureCodeNone, ""
	}
	code, detail := "", ""
	switch {
	case errors.Is(err, errPendingAdvisorPostCommitTarget):
		code = allocateFailureCodePendingPostCommit
		var pending *pendingPostCommitBlockedError
		if errors.As(err, &pending) && pending.withRev {
			detail = fmt.Sprintf("revision=%d", pending.revision)
		}
	case errors.Is(err, ErrDefaultShareResidualEmptyWithOwner):
		code = allocateFailureCodeDefaultShareResidual
		// The error text already carries the computed inputs that distinguish
		// capacity exhaustion from a compute defect in the eligible/fixed sets.
		detail = err.Error()
	}
	if code == "" {
		code, detail = bulkhead.ClassifyAllocateFailure(err)
	}
	if len(detail) > maxAllocateFailureDetail {
		detail = detail[:maxAllocateFailureDetail]
	}
	return code, detail
}
