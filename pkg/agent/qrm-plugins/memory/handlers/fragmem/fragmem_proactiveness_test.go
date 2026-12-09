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

package fragmem

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	coreproactiveness "github.com/kubewharf/katalyst-core/pkg/metaserver/nodeparameter/proactiveness"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/parameter"
)

type parameterTestManager struct{ capability coreproactiveness.Service }

func (m *parameterTestManager) Proactiveness() coreproactiveness.Service { return m.capability }
func (m *parameterTestManager) Run(ctx context.Context)                  { <-ctx.Done() }

type baselineRecorder struct {
	coreproactiveness.Service
	target             *int64
	calls              int
	actual             int32
	updateErr, readErr error
	reads              int
	owner              string
}

func (r *baselineRecorder) UpdateBaseline(target *int64) error {
	r.target = target
	r.calls++
	return r.updateErr
}

func (r *baselineRecorder) Get(owner string) (parameter.Snapshot[int32], error) {
	r.reads++
	r.owner = owner
	return parameter.Snapshot[int32]{Actual: r.actual}, r.readErr
}

type proactivenessMetricRecorder struct {
	metrics.DummyMetrics
	calls int
	name  string
	value int64
	kind  metrics.MetricTypeName
	tags  []metrics.MetricTag
}

func (r *proactivenessMetricRecorder) StoreInt64(name string, value int64, kind metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	r.calls++
	r.name, r.value, r.kind = name, value, kind
	r.tags = append([]metrics.MetricTag(nil), tags...)
	return nil
}

func TestVMCompactionProactivenessObservesActualValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		configured         bool
		updateErr, readErr error
	}{
		{name: "configured", configured: true},
		{name: "unconfigured"},
		{name: "update failed", configured: true, updateErr: errors.New("invalid configuration")},
		{name: "read failed", readErr: errors.New("sysctl unavailable")},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := &baselineRecorder{actual: 7, updateErr: tc.updateErr, readErr: tc.readErr}
			meta := &metaserver.MetaServer{NodeParameterManager: &parameterTestManager{capability: recorder}}
			dynamicConf := dynamicconfig.NewDynamicAgentConfiguration()
			conf := dynamicconfig.NewConfiguration()
			if tc.configured {
				value := int64(20)
				conf.VMCompactionProactiveness = &value
			}
			dynamicConf.SetDynamicConfiguration(conf)
			emitter := &proactivenessMetricRecorder{}
			SetVMCompactionProactiveness(nil, nil, dynamicConf, emitter, meta)
			require.Equal(t, 1, recorder.calls)
			require.Equal(t, 1, recorder.reads)
			require.Empty(t, recorder.owner, "observation must not depend on a Pod lease")
			if tc.readErr != nil {
				require.Zero(t, emitter.calls, "read failure must not emit a zero value")
				return
			}
			require.Equal(t, 1, emitter.calls)
			require.Equal(t, "async_handler_vm_compaction_proactiveness", emitter.name)
			require.Equal(t, int64(7), emitter.value, "emit actual, not configured target")
			require.Equal(t, metrics.MetricTypeNameRaw, emitter.kind)
		})
	}
}

func TestVMCompactionProactivenessMetricFollowsEmitterReplacement(t *testing.T) {
	t.Parallel()
	recorder := &baselineRecorder{actual: 20}
	meta := &metaserver.MetaServer{NodeParameterManager: &parameterTestManager{capability: recorder}}
	pool := metricspool.NewCustomMetricsEmitterPool(metricspool.DummyMetricsEmitterPool{})
	emitter := pool.GetDefaultMetricsEmitter()
	first := &proactivenessMetricRecorder{}
	pool.SetDefaultMetricsEmitter((&metrics.MetricTagWrapper{MetricEmitter: first}).WithTags("", metrics.MetricTag{Key: "cluster", Val: "test"}))
	SetVMCompactionProactiveness(nil, nil, nil, emitter, meta)
	require.Equal(t, 1, first.calls)
	require.Equal(t, int64(20), first.value)
	require.Contains(t, first.tags, metrics.MetricTag{Key: "cluster", Val: "test"})
	second := &proactivenessMetricRecorder{}
	pool.SetDefaultMetricsEmitter(second)
	recorder.actual = 40
	SetVMCompactionProactiveness(nil, nil, nil, emitter, meta)
	require.Equal(t, 1, second.calls)
	require.Equal(t, int64(40), second.value)
	require.Empty(t, second.tags)
	require.Equal(t, 1, first.calls, "old emitter must not receive later observations")
}

func TestVMCompactionProactivenessPassesConfigurationWithoutNarrowing(t *testing.T) {
	t.Parallel()
	recorder := &baselineRecorder{}
	meta := &metaserver.MetaServer{NodeParameterManager: &parameterTestManager{capability: recorder}}
	dynamicConf := dynamicconfig.NewDynamicAgentConfiguration()
	for _, value := range []int64{0, 100, -1, 101, 1 << 32, 1 << 40, 1<<63 - 1} {
		next := dynamicconfig.NewConfiguration()
		next.FragMemConfiguration.VMCompactionProactiveness = &value
		dynamicConf.SetDynamicConfiguration(next)
		before := recorder.calls
		SetVMCompactionProactiveness(nil, nil, dynamicConf, nil, meta)
		require.Equal(t, before+1, recorder.calls, "validation belongs to the parameter manager")
		require.NotNil(t, recorder.target)
		require.Equal(t, value, *recorder.target)
	}
	dynamicConf.SetDynamicConfiguration(dynamicconfig.NewConfiguration())
	SetVMCompactionProactiveness(nil, nil, dynamicConf, nil, meta)
	require.Nil(t, recorder.target)
	SetVMCompactionProactiveness(nil, nil, nil, nil, meta)
	require.Nil(t, recorder.target)
	SetVMCompactionProactiveness(nil, nil, nil, nil, nil)
}
