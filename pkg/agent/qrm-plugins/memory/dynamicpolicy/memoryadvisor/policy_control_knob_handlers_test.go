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

package memoryadvisor

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/advisorsvc"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/config"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

func testControlKnobHandler(fn func() error) MemoryControlKnobHandler {
	return func(_ *config.Configuration, _ interface{}, _ *dynamicconfig.DynamicAgentConfiguration,
		_ metrics.MetricEmitter, _ *metaserver.MetaServer, _, _ string,
		_ *advisorsvc.CalculationInfo, _ state.PodResourceEntries,
	) error {
		return fn()
	}
}

func TestControlKnobHandlerAliasesDispatchOncePerEntry(t *testing.T) {
	t.Parallel()
	first, second, other := MemoryControlKnobName(t.Name()+"/first"), MemoryControlKnobName(t.Name()+"/second"), MemoryControlKnobName(t.Name()+"/other")
	for _, name := range []MemoryControlKnobName{first, second, other} {
		name := name
		t.Cleanup(func() { memoryControlKnobHandlers.Delete(name) })
	}
	calls, independent := 0, 0
	failure := errors.New("handler failed")
	RegisterControlKnobHandler(first, testControlKnobHandler(func() error { calls++; return failure }), second)
	RegisterControlKnobHandler(other, testControlKnobHandler(func() error { independent++; return nil }))
	handlers := GetRegisteredControlKnobHandlerDispatches()
	for _, names := range [][]MemoryControlKnobName{{first, second, other}, {second}, {first}, {first, second}} {
		values := make(map[string]string)
		for _, name := range names {
			values[string(name)] = "value"
		}
		before := calls
		var failures []error
		for name, handler := range handlers.ForValues(values) {
			require.Contains(t, values, string(name), "representative must be an incoming key")
			if err := handler(nil, nil, nil, nil, nil, "", "", nil, nil); err != nil {
				failures = append(failures, err)
			}
		}
		require.Equal(t, before+1, calls, "failure must not dispatch sibling aliases again")
		require.Equal(t, []error{failure}, failures)
	}
	require.Equal(t, 1, independent, "independent advice must still run")
	require.Empty(t, handlers.ForValues(nil))
	require.Empty(t, handlers.ForValues(map[string]string{"unregistered": "1"}))
	for _, name := range []MemoryControlKnobName{first, second} {
		require.ErrorIs(t, GetRegisteredControlKnobHandlers()[name](nil, nil, nil, nil, nil, "", "", nil, nil), failure,
			"legacy registry lookup must retain both keys")
	}
}

func TestControlKnobHandlerAliasReplacementSnapshot(t *testing.T) {
	t.Parallel()
	first, second := MemoryControlKnobName(t.Name()+"/first"), MemoryControlKnobName(t.Name()+"/second")
	t.Cleanup(func() { memoryControlKnobHandlers.Delete(first); memoryControlKnobHandlers.Delete(second) })
	calls := 0
	handler := testControlKnobHandler(func() error { calls++; return nil })
	RegisterControlKnobHandler(first, handler, second)
	before := GetRegisteredControlKnobHandlerDispatches()
	// Separate registration is independent even for the same function value.
	RegisterControlKnobHandler(second, handler)
	values := map[string]string{string(first): "1", string(second): "2"}
	require.Len(t, before.ForValues(values), 1)
	require.Len(t, GetRegisteredControlKnobHandlerDispatches().ForValues(values), 2)
	for _, selected := range GetRegisteredControlKnobHandlerDispatches().ForValues(values) {
		require.NoError(t, selected(nil, nil, nil, nil, nil, "", "", nil, nil))
	}
	require.Equal(t, 2, calls)
}
