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

package evictionmanager

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clocks "k8s.io/utils/clock"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	endpointpkg "github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/endpoint"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/record"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

type collectionBarrierEndpoint struct {
	pluginSkeleton
	threshold func(context.Context) (*pluginapi.ThresholdMetResponse, error)
}

func (e *collectionBarrierEndpoint) GetEvictPods(context.Context, *pluginapi.GetEvictPodsRequest) (*pluginapi.GetEvictPodsResponse, error) {
	return &pluginapi.GetEvictPodsResponse{}, nil
}

func (e *collectionBarrierEndpoint) ThresholdMet(ctx context.Context, _ *pluginapi.GetThresholdMetRequest) (*pluginapi.ThresholdMetResponse, error) {
	return e.threshold(ctx)
}

func (e *collectionBarrierEndpoint) GetTopEvictionPods(context.Context, *pluginapi.GetTopEvictionPodsRequest) (*pluginapi.GetTopEvictionPodsResponse, error) {
	return &pluginapi.GetTopEvictionPodsResponse{}, nil
}

func TestCollectionCallsEndpointsConcurrently(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 2)
	release, done := make(chan struct{}), make(chan struct{})
	m := &EvictionManger{conf: config.NewConfiguration(), clock: clocks.RealClock{}, emitter: metrics.DummyMetrics{}, recordManager: &record.DummyEvictionRecordManager{}}
	m.endpoints = make(map[string]endpointpkg.Endpoint)
	for _, name := range []string{"a", "b"} {
		m.endpoints[name] = &collectionBarrierEndpoint{threshold: func(context.Context) (*pluginapi.ThresholdMetResponse, error) {
			entered <- struct{}{}
			<-release
			return &pluginapi.ThresholdMetResponse{}, nil
		}}
	}
	go func() { _, _ = m.collectEvictionResult(context.Background(), nil); close(done) }()
	<-entered
	concurrent := false
	select {
	case <-entered:
		concurrent = true
	case <-time.After(time.Second):
	}
	close(release)
	<-done
	require.True(t, concurrent, "one endpoint must not prevent another from starting its RPC")
}

func TestCollectionRejectsReplacedEndpointResponse(t *testing.T) {
	t.Parallel()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m := &EvictionManger{conf: config.NewConfiguration(), clock: clocks.RealClock{}, emitter: metrics.DummyMetrics{}, recordManager: &record.DummyEvictionRecordManager{}}
	m.endpoints = map[string]endpointpkg.Endpoint{"old": &collectionBarrierEndpoint{threshold: func(context.Context) (*pluginapi.ThresholdMetResponse, error) {
		close(entered)
		<-release
		return &pluginapi.ThresholdMetResponse{MetType: pluginapi.ThresholdMetType_HARD_MET}, nil
	}}}
	var collector *evictionRespCollector
	go func() { collector, _ = m.collectEvictionResult(context.Background(), nil); close(done) }()
	<-entered
	m.endpointLock.Lock()
	delete(m.endpoints, "old")
	m.endpointLock.Unlock()
	close(release)
	<-done
	require.Empty(t, collector.currentMetThresholds, "a removed endpoint cannot publish a late HARD_MET")
}

func TestCollectionDoesNotHoldEndpointLockAcrossRPC(t *testing.T) {
	t.Parallel()
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	m := &EvictionManger{conf: config.NewConfiguration(), clock: clocks.RealClock{}, emitter: metrics.DummyMetrics{}, recordManager: &record.DummyEvictionRecordManager{}}
	m.endpoints = map[string]endpointpkg.Endpoint{"blocked": &collectionBarrierEndpoint{threshold: func(context.Context) (*pluginapi.ThresholdMetResponse, error) {
		close(entered)
		<-release
		return &pluginapi.ThresholdMetResponse{}, nil
	}}}
	go func() { _, _ = m.collectEvictionResult(context.Background(), nil); close(finished) }()
	<-entered
	updated := make(chan struct{})
	go func() { m.endpointLock.Lock(); delete(m.endpoints, "blocked"); m.endpointLock.Unlock(); close(updated) }()
	var available bool
	select {
	case <-updated:
		available = true
	case <-time.After(time.Second):
	}
	close(release)
	<-finished
	<-updated
	require.True(t, available, "slow RPC must not block endpoint lifecycle changes")
}
