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
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead"
)

// The metric layer truncates tag values at 255 characters, so a stable code has
// to be derived from the error chain rather than from the message.
func TestAllocateFailureDiagnosticsCodes(t *testing.T) {
	t.Parallel()

	pending := &pendingPostCommitBlockedError{source: "Allocate", revision: 7, withRev: true, err: context.Canceled}
	code, detail := allocateFailureDiagnostics(pending)
	require.Equal(t, allocateFailureCodePendingPostCommit, code)
	require.Contains(t, detail, "revision=7")
	require.Equal(t, "Allocate blocked by pending advisor post-commit target revision 7: context canceled", pending.Error())
	require.True(t, errors.Is(pending, errPendingAdvisorPostCommitTarget))
	require.True(t, errors.Is(pending, context.Canceled))

	residual := fmt.Errorf("%w: expectedQuantity=2 candidate=8 ownerContainers=1 ownerCPUs=4",
		ErrDefaultShareResidualEmptyWithOwner)
	code, detail = allocateFailureDiagnostics(residual)
	require.Equal(t, allocateFailureCodeDefaultShareResidual, code)
	require.Contains(t, detail, "ownerContainers=1")

	code, detail = allocateFailureDiagnostics(bulkhead.ErrTopologyDeferred)
	require.Equal(t, bulkhead.AllocateFailureCodeTopologyDeferred, code)
	require.Empty(t, detail)

	code, detail = allocateFailureDiagnostics(errors.New("unrelated"))
	require.Equal(t, bulkhead.AllocateFailureCodeOther, code)
	require.Empty(t, detail)

	code, detail = allocateFailureDiagnostics(nil)
	require.Equal(t, bulkhead.AllocateFailureCodeNone, code)
	require.Empty(t, detail)
}

// A long failure must never rely on the raw message: the detail tag stays under
// the metrics limit even when the wrapped text is far longer.
func TestAllocateFailureDetailStaysUnderTagLimit(t *testing.T) {
	t.Parallel()

	residual := fmt.Errorf("%w: %s", ErrDefaultShareResidualEmptyWithOwner, strings.Repeat("x", 400))
	_, detail := allocateFailureDiagnostics(residual)
	require.LessOrEqual(t, len(detail), maxAllocateFailureDetail)
}
