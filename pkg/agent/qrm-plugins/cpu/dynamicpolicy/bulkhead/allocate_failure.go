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

package bulkhead

import (
	"errors"

	bulkheadutils "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/utils"
)

// Allocate failure codes exposed at the bulkhead boundary. They are a bounded
// enum so a failure can be grouped and alerted on regardless of how long the
// wrapped error text is: the raw message is exported as "error_message", which
// the metrics layer truncates, so it cannot serve as a grouping key.
//
// The topology-engine classification itself lives in bulkhead/utils so this
// package never imports the topology internals directly.
const (
	AllocateFailureCodeNone             = bulkheadutils.TopologyFailureCodeNone
	AllocateFailureCodeDeadlineExceeded = bulkheadutils.TopologyFailureCodeDeadlineExceeded
	AllocateFailureCodeReplanExceeded   = bulkheadutils.TopologyFailureCodeReplanExceeded
	AllocateFailureCodeWriteExceeded    = bulkheadutils.TopologyFailureCodeWriteExceeded
	AllocateFailureCodePlanStale        = bulkheadutils.TopologyFailureCodePlanStale
	AllocateFailureCodeTopologyDeferred = "topology_deferred"
	AllocateFailureCodeOther            = bulkheadutils.TopologyFailureCodeOther
)

// ClassifyAllocateFailure maps a bulkhead-originated error to a stable code plus
// a bounded detail string holding only mechanism numbers.
func ClassifyAllocateFailure(err error) (string, string) {
	if err == nil {
		return AllocateFailureCodeNone, ""
	}
	if errors.Is(err, ErrTopologyDeferred) {
		return AllocateFailureCodeTopologyDeferred, ""
	}
	return bulkheadutils.ClassifyTopologyFailure(err)
}
