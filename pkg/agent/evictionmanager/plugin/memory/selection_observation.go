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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

// mappingErrorSummary retains original causes for errors.Is without formatting
// one error string per UID. Only a bounded sample is rendered in routine logs.
type mappingErrorSummary struct {
	causes  []error
	samples []string
}

func (s *mappingErrorSummary) add(uid string, err error) {
	if err == nil {
		return
	}
	s.causes = append(s.causes, err)
	if len(s.samples) < 3 {
		if len(uid) > 80 {
			uid = uid[:80]
		}
		s.samples = append(s.samples, uid)
	}
}

func (s *mappingErrorSummary) err() error {
	if len(s.causes) == 0 {
		return nil
	}
	return s
}

func (s *mappingErrorSummary) Error() string {
	if len(s.causes) == 0 {
		return ""
	}
	cause := s.causes[0].Error()
	if len(cause) > 256 {
		cause = cause[:256]
	}
	return fmt.Sprintf("pod mapping failures=%d sample_uids=%s first_error=%s", len(s.causes), strings.Join(s.samples, ","), cause)
}

func (s *mappingErrorSummary) Is(target error) bool {
	for _, cause := range s.causes {
		if errors.Is(cause, target) {
			return true
		}
	}
	return false
}

func recordMemorySelectionStage(emitter metrics.MetricEmitter, stage, result string, started time.Time) {
	if emitter == nil {
		return
	}
	_ = emitter.StoreFloat64("memory_eviction_selection_duration_ms", float64(time.Since(started))/float64(time.Millisecond), metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "stage", Val: stage}, metrics.MetricTag{Key: "result", Val: result})
	if stage == "total" {
		_ = emitter.StoreInt64("memory_eviction_selection_result_count", 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "result", Val: result})
	}
}
