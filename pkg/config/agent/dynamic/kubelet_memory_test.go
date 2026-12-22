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

package dynamic

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
)

func TestKubeletConfigRequiredForMemorySnapshot(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		mutate    func(*Configuration)
		nilConfig bool
		want      bool
	}{
		{name: "nil", nilConfig: true},
		{name: "system disabled", mutate: func(c *Configuration) { c.EnableSystemLevelEviction = false }},
		{name: "default policies", mutate: func(c *Configuration) { c.EnableSystemLevelEviction = true }, want: false},
		{name: "full kubelet source", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
		}, want: true},
		{name: "reclaimed kubelet source", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemReclaimedEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
		}, want: true},
		{name: "invalid full valid reclaimed", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr("invalid")
			c.SystemReclaimedEvictionPolicy = policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
		}, want: true},
		{name: "invalid reclaimed valid full", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemReclaimedEvictionPolicy = true, policyPtr("invalid")
			c.SystemEvictionPolicy = policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
		}, want: true},
		{name: "unrelated source only", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerSystemWatermark)
		}, want: false},
		{name: "invalid reserve override", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
			q := resource.MustParse("-1")
			c.SystemKubeletMemoryReserveOverride = &q
		}, want: false},
		{name: "ignored threshold override", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
			v := "0%"
			c.SystemKubeletMemoryHardThresholdOverride = &v
		}, want: false},
		{name: "custom threshold without reserve translation", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
			c.SystemKubeletMemoryHardThresholdOverride = policyPtr("6Gi")
		}, want: false},
		{name: "valid overrides with follow source", mutate: func(c *Configuration) {
			c.EnableSystemLevelEviction, c.SystemEvictionPolicy = true, policyPtr(evictionconfig.SystemEvictionTriggerKubeletAllocatableMemory)
			q, v := resource.MustParse("0"), "5%"
			c.SystemKubeletMemoryReserveOverride, c.SystemKubeletMemoryHardThresholdOverride = &q, &v
		}, want: true},
	} {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.nilConfig {
				require.False(t, (*Configuration)(nil).KubeletConfigRequiredForMemorySnapshot())
				return
			}
			c := NewConfiguration()
			if tt.mutate != nil {
				tt.mutate(c)
			}
			require.Equal(t, tt.want, c.KubeletConfigRequiredForMemorySnapshot())
		})
	}
}

func policyPtr(v string) *string { return &v }
