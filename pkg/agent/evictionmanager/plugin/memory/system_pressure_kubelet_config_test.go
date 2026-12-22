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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/kubeletconfig"
	kubeletmetric "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/kubelet"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/syntax"
)

type memoryConfigFetchFunc func(context.Context) (*native.KubeletConfiguration, error)

func (f memoryConfigFetchFunc) GetKubeletConfig(ctx context.Context) (*native.KubeletConfiguration, error) {
	return f(ctx)
}

type memoryConfigGauge struct {
	metrics.DummyMetrics
	value int64
}

func (m *memoryConfigGauge) StoreInt64(name string, value int64, _ metrics.MetricTypeName, _ ...metrics.MetricTag) error {
	if name == metricsNameKubeletMemoryConfigError {
		m.value = value
	}
	return nil
}

func TestKubeletMemoryConfigErrorGaugeFollowsPolicy(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	emitter := &memoryConfigGauge{}
	p.emitter = emitter
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(context.Context) (*native.KubeletConfiguration, error) {
		return nil, errors.New("configz unavailable")
	})
	p.detectSystemPressures(context.Background())
	require.Equal(t, int64(1), emitter.value)
	c := syntax.DeepCopy(p.dynamicConfig.GetDynamicConfiguration()).(*dynamic.Configuration)
	c.SystemKubeletMemoryHardThresholdOverride = exprPtr("5")
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.Zero(t, emitter.value, "custom threshold without reserve no longer requires config")
	require.True(t, p.evictionTriggered)
	c = syntax.DeepCopy(c).(*dynamic.Configuration)
	c.SystemKubeletMemoryHardThresholdOverride = nil
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.Equal(t, int64(1), emitter.value)
	c = syntax.DeepCopy(c).(*dynamic.Configuration)
	c.SystemEvictionPolicy = exprPtr("disabled")
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.Zero(t, emitter.value)
	p.metaServer.KubeletConfigFetcher = kubeletconfig.NewFakeKubeletConfigFetcher(native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "invalid"}})
	c = syntax.DeepCopy(c).(*dynamic.Configuration)
	c.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory")
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.Equal(t, int64(1), emitter.value, "invalid consumed kubelet threshold is a config error")
}

func TestKubeletMemoryConfigDemand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, full, reclaimed, reserve, hard string
		enabled, want                        bool
	}{
		{name: "defaults", enabled: true},
		{name: "follow", full: "kubelet-allocatable-memory", enabled: true, want: true},
		{name: "custom threshold only", full: "kubelet-allocatable-memory", hard: "6", enabled: true},
		{name: "custom reserve", full: "kubelet-allocatable-memory", reserve: "20", enabled: true, want: true},
		{name: "zero reserve", full: "kubelet-allocatable-memory", reserve: "0", enabled: true, want: true},
		{name: "both custom", full: "kubelet-allocatable-memory", reserve: "20", hard: "5", enabled: true, want: true},
		{name: "ignored hard", full: "kubelet-allocatable-memory", hard: "0%", enabled: true},
		{name: "invalid hard", full: "kubelet-allocatable-memory", hard: "0Gi", enabled: true},
		{name: "negative reserve", full: "kubelet-allocatable-memory", reserve: "-1", enabled: true},
		{name: "system disabled", full: "kubelet-allocatable-memory"},
		{name: "reclaimed only", full: "disabled", reclaimed: "kubelet-allocatable-memory", enabled: true, want: true},
		{name: "invalid full valid reclaimed", full: "invalid", reclaimed: "kubelet-allocatable-memory", enabled: true, want: true},
		{name: "both policies", full: "kubelet-allocatable-memory", reclaimed: "kubelet-allocatable-memory", enabled: true, want: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			c := dynamic.NewConfiguration()
			c.EnableSystemLevelEviction = tt.enabled
			if tt.full != "" {
				c.SystemEvictionPolicy = &tt.full
			}
			if tt.reclaimed != "" {
				c.SystemReclaimedEvictionPolicy = &tt.reclaimed
			}
			if tt.reserve != "" {
				q := resource.MustParse(tt.reserve)
				c.SystemKubeletMemoryReserveOverride = &q
			}
			if tt.hard != "" {
				c.SystemKubeletMemoryHardThresholdOverride = &tt.hard
			}
			p.dynamicConfig.SetDynamicConfiguration(c)
			var calls int32
			p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
				atomic.AddInt32(&calls, 1)
				_, hasDeadline := ctx.Deadline()
				require.True(t, hasDeadline)
				return &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "10"}, EvictionHard: map[string]string{"memory.available": "5"}}, nil
			})
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
			p.detectSystemPressures(context.Background())
			if tt.want {
				require.Equal(t, int32(1), atomic.LoadInt32(&calls))
			} else {
				require.Zero(t, atomic.LoadInt32(&calls))
			}
			// Decision reading/revalidation must never perform more network I/O.
			_, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, tt.want, atomic.LoadInt32(&calls) == 1)
		})
	}
}

func TestKubeletMemoryConfigFailureRecoveryPreservesOtherSources(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	c := p.dynamicConfig.GetDynamicConfiguration()
	c.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory || system-watermark")
	c.SystemFreeMemoryThresholdMinimum = 10
	setWatermarkTestSample(p, 0, 100, 0)
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	failed := false
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(context.Context) (*native.KubeletConfiguration, error) {
		if failed {
			return nil, errors.New("configz unavailable")
		}
		return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}}, nil
	})
	p.detectSystemPressures(context.Background())
	require.NotNil(t, p.kubeletDecision)
	failed = true
	p.detectSystemPressures(context.Background())
	require.Nil(t, p.kubeletConfig, "failure must not retain previous successful config")
	require.Nil(t, p.kubeletDecision)
	require.ErrorIs(t, p.kubeletConfigError, errKubeletMemoryConfig)
	response, err := p.ThresholdMet(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, response.MetType, "other OR source remains usable")
	failed = false
	p.detectSystemPressures(context.Background())
	require.NotNil(t, p.kubeletDecision)
	require.NoError(t, p.kubeletConfigError)
}

func TestKubeletMemoryConfigFetchOutsideDetectionLock(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	p.detectSystemPressures(context.Background())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
		close(entered)
		select {
		case <-release:
			return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	go func() { p.detectSystemPressures(context.Background()); close(done) }()
	<-entered
	readDone := make(chan *pluginapi.ThresholdMetResponse, 1)
	go func() { response, _ := p.ThresholdMet(context.Background(), nil); readDone <- response }()
	select {
	case response := <-readDone:
		require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, response.MetType)
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("configz I/O held the detection lock")
	}
	close(release)
	<-done
}

func TestKubeletMemoryConfigPreparationSurvivesDecisionRevocation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		before, after int64
		kubeletHit    bool
	}{
		{name: "pressure appears", before: 6, after: 4, kubeletHit: true},
		{name: "pressure recovers", before: 4, after: 6},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, mf := kubeletTestPlugin()
			conf := p.dynamicConfig.GetDynamicConfiguration()
			conf.SystemEvictionPolicy = exprPtr("kubelet-allocatable-memory || system-watermark")
			conf.SystemFreeMemoryThresholdMinimum = 10
			setWatermarkTestSample(p, 100, 100, 0)
			sample := kubeletTestSnapshot()
			sample.AvailableBytes = tt.before
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, sample)
			p.detectSystemPressures(context.Background())
			generation, configGeneration := p.detectionGeneration, p.detectionConfigGeneration
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
				close(entered)
				select {
				case <-release:
					return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); <-done })
			go func() { p.detectSystemPressures(ctx); close(done) }()
			<-entered
			next := *sample
			next.AvailableBytes, next.SampleTime = tt.after, time.Now()
			mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, &next)
			setWatermarkTestSample(p, 0, 100, 0)
			response, err := p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_NOT_MET, response.MetType, "revalidation only revokes the old decision")
			p.Lock()
			revokedGeneration, revokedConfigGeneration := p.detectionGeneration, p.detectionConfigGeneration
			p.Unlock()
			require.Equal(t, configGeneration, revokedConfigGeneration)
			require.Greater(t, revokedGeneration, generation)
			close(release)
			<-done
			require.Same(t, conf, p.dynamicConfig.GetDynamicConfiguration())
			require.NotNil(t, p.kubeletDecision, "old decision revocation must not discard config preparation")
			require.Equal(t, tt.after, p.kubeletDecision.Available)
			for _, detector := range p.detectors {
				switch detector.source {
				case evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory:
					require.True(t, detector.sampled)
					require.Equal(t, tt.kubeletHit, detector.result.fullEviction)
				case evictionconfig.SystemEvictionTriggerSystemWatermark:
					require.True(t, detector.sampled)
					require.True(t, detector.result.fullEviction, "new round must collect independent sources too")
				}
			}
			require.Greater(t, p.detectionGeneration, revokedGeneration)
			response, err = p.ThresholdMet(context.Background(), nil)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ThresholdMetType_HARD_MET, response.MetType)
		})
	}
}

func TestKubeletMemoryConfigChangeDuringPreparation(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	p.detectSystemPressures(context.Background())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
		close(entered)
		select {
		case <-release:
			return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	go func() { p.detectSystemPressures(context.Background()); close(done) }()
	<-entered
	old := p.dynamicConfig.GetDynamicConfiguration()
	next := syntax.DeepCopy(old).(*dynamic.Configuration)
	next.SystemKubeletMemoryHardThresholdOverride = exprPtr("1")
	p.dynamicConfig.SetDynamicConfiguration(next)
	close(release)
	<-done
	require.False(t, p.evictionTriggered)
	require.True(t, p.detectionTime.IsZero(), "old-config preparation must not publish a decision")
	p.detectSystemPressures(context.Background()) // custom threshold skips configz
	require.False(t, p.evictionTriggered)
	require.NotNil(t, p.kubeletDecision)
	require.Equal(t, int64(1), p.kubeletDecision.Threshold)
}

func TestKubeletMemoryConfigPreparationRejectsABARound(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	p.detectSystemPressures(context.Background())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
		close(entered)
		select {
		case <-release:
			return &native.KubeletConfiguration{EvictionHard: map[string]string{"memory.available": "5"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	go func() { p.detectSystemPressures(context.Background()); close(done) }()
	<-entered
	old := p.dynamicConfig.GetDynamicConfiguration()
	next := syntax.DeepCopy(old).(*dynamic.Configuration)
	next.SystemKubeletMemoryHardThresholdOverride = exprPtr("1")
	// Exercise the same invalidation hooks as a rapid A -> B -> A publication.
	p.Lock()
	configGeneration := p.detectionConfigGeneration
	p.invalidateSystemDetection(old, next)
	p.invalidateSystemDetection(next, old)
	invalidatedGeneration := p.detectionConfigGeneration
	p.Unlock()
	require.Equal(t, configGeneration+2, invalidatedGeneration)
	close(release)
	<-done
	require.True(t, p.detectionTime.IsZero())
	require.Nil(t, p.kubeletDecision, "matching config values cannot resurrect a preceding round")
}

func TestKubeletMemoryConfigPreparationCancellation(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, kubeletTestSnapshot())
	entered, done := make(chan struct{}), make(chan struct{})
	p.metaServer.KubeletConfigFetcher = memoryConfigFetchFunc(func(ctx context.Context) (*native.KubeletConfiguration, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { p.detectSystemPressures(ctx); close(done) }()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("config preparation ignored cancellation")
	}
	require.Nil(t, p.kubeletDecision)
	require.False(t, p.evictionTriggered)
}

func TestKubeletMemoryReservationValidationOwnedByPolicy(t *testing.T) {
	t.Parallel()
	for _, enforcement := range []string{"", `,"enforceNodeAllocatable":null`, `,"enforceNodeAllocatable":[]`, `,"enforceNodeAllocatable":["none"]`, `,"enforceNodeAllocatable":["pods"]`} {
		enforcement := enforcement
		t.Run(enforcement, func(t *testing.T) {
			t.Parallel()
			var config native.KubeletConfiguration
			require.NoError(t, json.Unmarshal([]byte(`{"systemReserved":{"memory":"10"},"evictionHard":{"memory.available":"5"}`+enforcement+`}`), &config))
			s := kubeletTestSnapshot()
			reserve, err := kubeletSystemReservedMemory(s, &config)
			require.NoError(t, err)
			require.Equal(t, int64(10), reserve)
			s.NodeCapacityBytes++
			_, err = kubeletSystemReservedMemory(s, &config)
			require.ErrorIs(t, err, errKubeletMemoryConfig)
			require.ErrorContains(t, err, "nodeCapacity=")
			require.ErrorContains(t, err, "podCapacity=")
			require.ErrorContains(t, err, "systemReserved=10")
			require.ErrorContains(t, err, "expectedBudget=")
			require.ErrorContains(t, err, "diff=-1")
			require.ErrorContains(t, err, "pageSize=")
		})
	}
	for _, reserve := range []string{"-1", "bad", "9223372036854775808", "110"} {
		reserve := reserve
		t.Run(reserve, func(t *testing.T) {
			t.Parallel()
			_, err := kubeletSystemReservedMemory(kubeletTestSnapshot(), &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": reserve}})
			require.ErrorIs(t, err, errKubeletMemoryConfig)
		})
	}
	// Missing reservation is valid zero when the observed capacity matches.
	s := kubeletTestSnapshot()
	s.NodeCapacityBytes = 100
	reserve, err := kubeletSystemReservedMemory(s, &native.KubeletConfiguration{})
	require.NoError(t, err)
	require.Zero(t, reserve)
	// Page-rounding support remains a budget validation detail, not collector logic.
	pageSize := int64(os.Getpagesize())
	s.NodeCapacityBytes = 16 * 1024 * 1024 * 1024
	budget := s.NodeCapacityBytes - 1000000000
	for _, capacity := range []int64{budget - budget%pageSize, budget + pageSize - budget%pageSize} {
		s.CapacityBytes = capacity
		reserve, err = kubeletSystemReservedMemory(s, &native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "1G"}})
		require.NoError(t, err, fmt.Sprint(capacity))
		require.Equal(t, int64(1000000000), reserve)
	}
}

func TestKubeletMemoryUnusedConfigurationFields(t *testing.T) {
	t.Parallel()
	p, mf := kubeletTestPlugin()
	c := p.dynamicConfig.GetDynamicConfiguration()
	s := kubeletTestSnapshot()
	s.NodeCapacityBytes = 0
	mf.SetByStringIndex(kubeletmetric.MemoryPressureSnapshotKey, s)
	p.metaServer.KubeletConfigFetcher = kubeletconfig.NewFakeKubeletConfigFetcher(native.KubeletConfiguration{SystemReserved: map[string]string{"memory": "invalid"}, EvictionHard: map[string]string{"memory.available": "5"}})
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered, "following must ignore unused reservation")
	q := resource.MustParse("20")
	c = syntax.DeepCopy(c).(*dynamic.Configuration)
	c.SystemKubeletMemoryReserveOverride = &q
	c.SystemKubeletMemoryHardThresholdOverride = exprPtr("5")
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.False(t, p.evictionTriggered)
	c = syntax.DeepCopy(c).(*dynamic.Configuration)
	c.SystemKubeletMemoryReserveOverride = nil
	p.dynamicConfig.SetDynamicConfiguration(c)
	p.detectSystemPressures(context.Background())
	require.True(t, p.evictionTriggered, "removing custom reserve clears its config failure")
}
