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

package cpusettopology

import (
	"context"
	"errors"
	"os"
	"testing"

	bulkheadapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/api"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/model"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	cgroupclient "github.com/kubewharf/katalyst-core/pkg/util/cgroup/client"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func findCapturedMetric(em *captureMetricEmitter, key string) (capturedMetric, bool) {
	for _, m := range em.metrics {
		if m.key == key {
			return m, true
		}
	}
	return capturedMetric{}, false
}

func tagValue(tags []metrics.MetricTag, key string) string {
	for _, tag := range tags {
		if tag.Key == key {
			return tag.Val
		}
	}
	return ""
}

func TestParseHexCPUMask(t *testing.T) {
	t.Parallel()

	single, err := parseHexCPUMask("f")
	if err != nil {
		t.Fatalf("parseHexCPUMask(f): %v", err)
	}
	if got := single.String(); got != "0-3" {
		t.Fatalf("parseHexCPUMask(f) = %q, want 0-3", got)
	}

	merged, err := parseHexCPUMask("ffffffff,ffffffff,ffffffff,ffffffff,ffffffff,ffffffff")
	if err != nil {
		t.Fatalf("parseHexCPUMask(192 merged): %v", err)
	}
	if merged.Size() != 192 {
		t.Fatalf("merged size = %d, want 192", merged.Size())
	}

	nonReclaim, err := parseHexCPUMask("ff8ff8ff,8ff8ff0f,f0ff0ff0,ff8ff8ff,8ff8ff0f,f0ff0ff0")
	if err != nil {
		t.Fatalf("parseHexCPUMask(nonReclaim): %v", err)
	}
	reclaim, err := parseHexCPUMask("00700700,700700f0,0f00f00f,00700700,700700f0,0f00f00f")
	if err != nil {
		t.Fatalf("parseHexCPUMask(reclaim): %v", err)
	}
	if nonReclaim.Size() != 136 || reclaim.Size() != 56 {
		t.Fatalf("split sizes = %d/%d, want 136/56", nonReclaim.Size(), reclaim.Size())
	}
	if !nonReclaim.Intersection(reclaim).IsEmpty() {
		t.Fatalf("expected disjoint nonReclaim and reclaim masks")
	}

	if _, err := parseHexCPUMask("xyz"); err == nil {
		t.Fatal("expected error for invalid hex mask")
	}
}

func TestParseSchedStatTopDomains(t *testing.T) {
	t.Parallel()

	sample := `
version 15
timestamp 123456
cpu0 0 0 0 0 0 0 0 0 0
domain0 00000001 0 0
domain1 00000003 0 0
cpu1 0 0 0 0 0 0 0 0 0
domain0 00000002 0 0
domain1 00000003 0 0
cpu2 0 0 0 0 0 0 0 0 0
`
	got, err := parseSchedStatTopDomains([]byte(sample))
	if err != nil {
		t.Fatalf("parseSchedStatTopDomains: %v", err)
	}
	if got[0].String() != "0-1" || got[1].String() != "0-1" {
		t.Fatalf("cpu0/cpu1 top domains = %s/%s, want 0-1/0-1", got[0], got[1])
	}
	if got[2].String() != "2" {
		t.Fatalf("isolated cpu2 top domain = %s, want 2", got[2])
	}

	if _, err := parseSchedStatTopDomains([]byte("version 15\n")); err == nil {
		t.Fatal("expected error when schedstat has no cpu lines")
	}
	if _, err := parseSchedStatTopDomains([]byte("domain0 00000001\n")); err == nil {
		t.Fatal("expected error when domain line precedes cpu line")
	}
	if _, err := parseSchedStatTopDomains([]byte("version abc\ncpu0 0\n")); err == nil {
		t.Fatal("expected error for invalid version line")
	}
}

func TestParseSchedStatTopDomainsVersion17(t *testing.T) {
	t.Parallel()

	sample := `
version 17
timestamp 123456
cpu0 0 0 0 0 0 0 0 0 0
domain0 SMT 00000001 0 0
domain1 MC 00000003 0 0
cpu1 0 0 0 0 0 0 0 0 0
domain0 SMT 00000002 0 0
domain1 MC 00000003 0 0
cpu2 0 0 0 0 0 0 0 0 0
`
	got, err := parseSchedStatTopDomains([]byte(sample))
	if err != nil {
		t.Fatalf("parseSchedStatTopDomains(v17): %v", err)
	}
	if got[0].String() != "0-1" || got[1].String() != "0-1" {
		t.Fatalf("cpu0/cpu1 top domains = %s/%s, want 0-1/0-1", got[0], got[1])
	}
	if got[2].String() != "2" {
		t.Fatalf("isolated cpu2 top domain = %s, want 2", got[2])
	}

	if _, err := parseSchedStatTopDomains([]byte("version 17\ncpu0 0\ndomain0 SMT\n")); err == nil {
		t.Fatal("expected error when version 17 domain line is missing cpumask")
	}
}

func TestPeriodicalHandlerEmitsMergedSchedDomainAndBridgeMetrics(t *testing.T) {
	t.Parallel()

	enabled := true
	emitter := &captureMetricEmitter{}
	cg := &fakeCgroupClient{
		version: cgroupclient.CgroupVersionV1,
		children: map[string][]string{
			"": {"kubepods", "sandboxes", "tiger", "bytecopy-sniffer-1", "disabled-slb", "vanished"},
		},
		cpus: map[string]machine.CPUSet{
			"kubepods":           machine.NewCPUSet(2, 3),
			"sandboxes":          machine.NewCPUSet(0, 1),
			"tiger":              machine.NewCPUSet(0, 1, 2, 3),
			"bytecopy-sniffer-1": machine.NewCPUSet(0, 1, 2, 3),
			"disabled-slb":       machine.NewCPUSet(0, 1, 2, 3),
		},
		schedLoadBalance: map[string]bool{
			"disabled-slb": false,
		},
		statErrors: map[string]error{
			"vanished": os.ErrNotExist,
		},
	}
	p := &CPUSetTopologyPlugin{
		cgroup: cg,
		readSchedStat: func() ([]byte, error) {
			return []byte(`
cpu0 0 0 0
domain0 f 0
cpu1 0 0 0
domain0 f 0
cpu2 0 0 0
domain0 f 0
cpu3 0 0 0
domain0 f 0
`), nil
		},
	}

	err := p.PeriodicalHandler(context.Background(), bulkheadapi.PeriodicalHandlerContext{
		Emitter:                       emitter,
		EffectiveEnabled:              &enabled,
		AppliedViewValidForPeriodical: true,
		AppliedView: &model.AppliedView{
			CPUSetPartitionView: model.CPUSetPartitionView{
				NonReclaimPool:   machine.NewCPUSet(2, 3),
				ReclaimEffective: machine.NewCPUSet(0, 1),
			},
		},
	})
	if err != nil {
		t.Fatalf("PeriodicalHandler: %v", err)
	}

	merged, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainMerged)
	if !ok || merged.val != 1 || tagValue(merged.tags, "cgroup_version") != "v1" || tagValue(merged.tags, "reason") != "merged_domain" {
		t.Fatalf("merged metric = %+v (ok=%v), want val=1 cgroup_version=v1 reason=merged_domain", merged, ok)
	}
	parts, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainTopPartitions)
	if !ok || parts.val != 1 || tagValue(parts.tags, "status") != "ok" {
		t.Fatalf("top partitions metric = %+v (ok=%v), want val=1 status=ok", parts, ok)
	}
	bridges, ok := findCapturedMetric(emitter, metricBulkheadTopLevelBridgeCgroups)
	if !ok || bridges.val != 2 || tagValue(bridges.tags, "status") != "ok" {
		t.Fatalf("bridge cgroups metric = %+v (ok=%v), want val=2 status=ok", bridges, ok)
	}
}

func TestPeriodicalHandlerEmitsSplitSchedDomainMetrics(t *testing.T) {
	t.Parallel()

	enabled := true
	emitter := &captureMetricEmitter{}
	cg := &fakeCgroupClient{
		version: cgroupclient.CgroupVersionV1,
		children: map[string][]string{
			"": {"kubepods", "sandboxes", "tiger", "system"},
		},
		cpus: map[string]machine.CPUSet{
			"kubepods":  machine.NewCPUSet(2, 3),
			"sandboxes": machine.NewCPUSet(0, 1),
			"tiger":     machine.NewCPUSet(0, 1),
			"system":    machine.NewCPUSet(0, 1),
		},
	}
	p := &CPUSetTopologyPlugin{
		cgroup: cg,
		readSchedStat: func() ([]byte, error) {
			return []byte(`
cpu0 0 0 0
domain0 3 0
cpu1 0 0 0
domain0 3 0
cpu2 0 0 0
domain0 c 0
cpu3 0 0 0
domain0 c 0
`), nil
		},
	}

	err := p.PeriodicalHandler(context.Background(), bulkheadapi.PeriodicalHandlerContext{
		Emitter:                       emitter,
		EffectiveEnabled:              &enabled,
		AppliedViewValidForPeriodical: true,
		AppliedView: &model.AppliedView{
			CPUSetPartitionView: model.CPUSetPartitionView{
				NonReclaimPool:   machine.NewCPUSet(2, 3),
				ReclaimEffective: machine.NewCPUSet(0, 1),
			},
		},
	})
	if err != nil {
		t.Fatalf("PeriodicalHandler: %v", err)
	}

	merged, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainMerged)
	if !ok || merged.val != 0 || tagValue(merged.tags, "reason") != "none" {
		t.Fatalf("merged metric = %+v (ok=%v), want val=0 reason=none", merged, ok)
	}
	parts, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainTopPartitions)
	if !ok || parts.val != 2 || tagValue(parts.tags, "status") != "ok" {
		t.Fatalf("top partitions metric = %+v (ok=%v), want val=2 status=ok", parts, ok)
	}
	bridges, ok := findCapturedMetric(emitter, metricBulkheadTopLevelBridgeCgroups)
	if !ok || bridges.val != 0 || tagValue(bridges.tags, "status") != "ok" {
		t.Fatalf("bridge cgroups metric = %+v (ok=%v), want val=0 status=ok", bridges, ok)
	}
}

func TestPeriodicalHandlerSkipsSchedDomainMetricsWhenDisabledOrInvalidView(t *testing.T) {
	t.Parallel()

	enabled := true
	disabled := false
	cases := []struct {
		name string
		in   bulkheadapi.PeriodicalHandlerContext
	}{
		{
			name: "disabled",
			in: bulkheadapi.PeriodicalHandlerContext{
				EffectiveEnabled:              &disabled,
				AppliedViewValidForPeriodical: true,
				AppliedView: &model.AppliedView{
					CPUSetPartitionView: model.CPUSetPartitionView{
						NonReclaimPool:   machine.NewCPUSet(2, 3),
						ReclaimEffective: machine.NewCPUSet(0, 1),
					},
				},
			},
		},
		{
			name: "invalid_applied_view",
			in: bulkheadapi.PeriodicalHandlerContext{
				EffectiveEnabled:              &enabled,
				AppliedViewValidForPeriodical: false,
				AppliedView: &model.AppliedView{
					CPUSetPartitionView: model.CPUSetPartitionView{
						NonReclaimPool:   machine.NewCPUSet(2, 3),
						ReclaimEffective: machine.NewCPUSet(0, 1),
					},
				},
			},
		},
		{
			name: "empty_reclaim",
			in: bulkheadapi.PeriodicalHandlerContext{
				EffectiveEnabled:              &enabled,
				AppliedViewValidForPeriodical: true,
				AppliedView: &model.AppliedView{
					CPUSetPartitionView: model.CPUSetPartitionView{
						NonReclaimPool:   machine.NewCPUSet(0, 1, 2, 3),
						ReclaimEffective: machine.NewCPUSet(),
					},
				},
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			emitter := &captureMetricEmitter{}
			tc.in.Emitter = emitter
			p := &CPUSetTopologyPlugin{
				cgroup: &fakeCgroupClient{version: cgroupclient.CgroupVersionV1},
				readSchedStat: func() ([]byte, error) {
					t.Fatal("readSchedStat must not be called when observation is skipped")
					return nil, nil
				},
			}
			if err := p.PeriodicalHandler(context.Background(), tc.in); err != nil {
				t.Fatalf("PeriodicalHandler: %v", err)
			}
			if len(emitter.metrics) != 0 {
				t.Fatalf("expected zero metrics, got %+v", emitter.metrics)
			}
		})
	}
}

func TestPeriodicalHandlerSchedStatReadErrorIsNonFatal(t *testing.T) {
	t.Parallel()

	enabled := true
	emitter := &captureMetricEmitter{}
	p := &CPUSetTopologyPlugin{
		cgroup: &fakeCgroupClient{
			version: cgroupclient.CgroupVersionV1,
			children: map[string][]string{
				"": {"kubepods", "sandboxes"},
			},
			cpus: map[string]machine.CPUSet{
				"kubepods":  machine.NewCPUSet(2, 3),
				"sandboxes": machine.NewCPUSet(0, 1),
			},
		},
		readSchedStat: func() ([]byte, error) {
			return nil, errors.New("procfs unavailable")
		},
	}

	err := p.PeriodicalHandler(context.Background(), bulkheadapi.PeriodicalHandlerContext{
		Emitter:                       emitter,
		EffectiveEnabled:              &enabled,
		AppliedViewValidForPeriodical: true,
		AppliedView: &model.AppliedView{
			CPUSetPartitionView: model.CPUSetPartitionView{
				NonReclaimPool:   machine.NewCPUSet(2, 3),
				ReclaimEffective: machine.NewCPUSet(0, 1),
			},
		},
	})
	if err != nil {
		t.Fatalf("PeriodicalHandler must not fail on schedstat read error, got: %v", err)
	}
	merged, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainMerged)
	if !ok || merged.val != 0 || tagValue(merged.tags, "reason") != "read_error" {
		t.Fatalf("merged metric = %+v (ok=%v), want val=0 reason=read_error", merged, ok)
	}
	parts, ok := findCapturedMetric(emitter, metricBulkheadSchedDomainTopPartitions)
	if !ok || parts.val != 0 || tagValue(parts.tags, "status") != "read_error" {
		t.Fatalf("top partitions metric = %+v (ok=%v), want val=0 status=read_error", parts, ok)
	}
	bridges, ok := findCapturedMetric(emitter, metricBulkheadTopLevelBridgeCgroups)
	if !ok || bridges.val != 0 || tagValue(bridges.tags, "status") != "ok" {
		t.Fatalf("bridge cgroups metric = %+v (ok=%v), want val=0 status=ok", bridges, ok)
	}
}
