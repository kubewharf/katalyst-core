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
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	bulkheadapi "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/bulkhead/api"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	cgroupclient "github.com/kubewharf/katalyst-core/pkg/util/cgroup/client"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

const (
	defaultProcSchedStatPath = "/proc/schedstat"

	metricBulkheadSchedDomainMerged        = "bulkhead_sched_domain_merged"
	metricBulkheadSchedDomainTopPartitions = "bulkhead_sched_domain_top_partitions"
	metricBulkheadTopLevelBridgeCgroups    = "bulkhead_top_level_bridge_cgroups"
)

type schedDomainIsolationReport struct {
	TopPartitions         int
	Merged                bool
	OverlapNonReclaimCPUs machine.CPUSet
	OverlapReclaimCPUs    machine.CPUSet
	TrackedCPUsObserved   int
}

func cgroupVersionMetricLabel(version cgroupclient.CgroupVersion) string {
	if version == cgroupclient.CgroupVersionV1 {
		return "v1"
	}
	return "v2"
}

// parseHexCPUMask parses a Linux cpumask formatted by cpumap_print_to_pagebuf
// (comma-separated 32-bit hex words in MSB-first order, where the rightmost
// word covers CPUs 0..31).
func parseHexCPUMask(mask string) (machine.CPUSet, error) {
	mask = strings.TrimSpace(mask)
	if mask == "" {
		return machine.CPUSet{}, fmt.Errorf("empty cpu mask")
	}
	parts := strings.Split(mask, ",")
	var cpus []int
	for i := len(parts) - 1; i >= 0; i-- {
		wordStr := strings.TrimSpace(parts[i])
		if wordStr == "" {
			return machine.CPUSet{}, fmt.Errorf("empty word in cpu mask %q", mask)
		}
		word, err := strconv.ParseUint(wordStr, 16, 32)
		if err != nil {
			return machine.CPUSet{}, fmt.Errorf("invalid hex word %q in cpu mask %q: %w", wordStr, mask, err)
		}
		base := (len(parts) - 1 - i) * 32
		for bit := 0; bit < 32; bit++ {
			if (word & (uint64(1) << uint(bit))) != 0 {
				cpus = append(cpus, base+bit)
			}
		}
	}
	return machine.NewCPUSet(cpus...), nil
}

// parseSchedStatTopDomains extracts the highest-level sched_domain cpumask per
// CPU from /proc/schedstat. CPUs with zero domain lines retain a singleton set
// representing an isolated CPU.
func parseSchedStatTopDomains(data []byte) (map[int]machine.CPUSet, error) {
	topDomainByCPU := map[int]machine.CPUSet{}
	curCPU := -1
	schedStatVersion := 0
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		name := fields[0]
		switch {
		case name == "version":
			if len(fields) < 2 {
				return nil, fmt.Errorf("invalid version line %q in schedstat", line)
			}
			v, err := strconv.Atoi(fields[1])
			if err != nil || v <= 0 {
				return nil, fmt.Errorf("invalid version line %q in schedstat", line)
			}
			schedStatVersion = v
		case strings.HasPrefix(name, "cpu"):
			idStr := strings.TrimPrefix(name, "cpu")
			id, err := strconv.Atoi(idStr)
			if err != nil || id < 0 {
				return nil, fmt.Errorf("invalid cpu line %q in schedstat", line)
			}
			curCPU = id
			topDomainByCPU[curCPU] = machine.NewCPUSet(curCPU)
		case strings.HasPrefix(name, "domain"):
			if curCPU < 0 {
				return nil, fmt.Errorf("domain line %q appeared before any cpu line", line)
			}
			// Linux 6.14+ (schedstat version 17) inserts the domain name before the cpumask.
			maskIdx := 1
			if schedStatVersion >= 17 {
				maskIdx = 2
			}
			if len(fields) <= maskIdx {
				return nil, fmt.Errorf("domain line %q missing cpumask", line)
			}
			domMask, err := parseHexCPUMask(fields[maskIdx])
			if err != nil {
				return nil, fmt.Errorf("parse domain line %q for cpu%d: %w", line, curCPU, err)
			}
			topDomainByCPU[curCPU] = domMask
		}
	}
	if len(topDomainByCPU) == 0 {
		return nil, fmt.Errorf("no cpu entries found in schedstat")
	}
	return topDomainByCPU, nil
}

func evaluateSchedDomainIsolation(
	topDomainByCPU map[int]machine.CPUSet,
	nonReclaim, reclaim machine.CPUSet,
) schedDomainIsolationReport {
	report := schedDomainIsolationReport{}
	tracked := nonReclaim.Union(reclaim)
	distinct := map[string]struct{}{}
	for _, cpu := range tracked.ToSliceNoSortInt() {
		dom, ok := topDomainByCPU[cpu]
		if !ok {
			continue
		}
		report.TrackedCPUsObserved++
		distinct[dom.String()] = struct{}{}
		ovNonReclaim := dom.Intersection(nonReclaim)
		ovReclaim := dom.Intersection(reclaim)
		if !ovNonReclaim.IsEmpty() && !ovReclaim.IsEmpty() {
			report.Merged = true
			report.OverlapNonReclaimCPUs = report.OverlapNonReclaimCPUs.Union(ovNonReclaim)
			report.OverlapReclaimCPUs = report.OverlapReclaimCPUs.Union(ovReclaim)
		}
	}
	report.TopPartitions = len(distinct)
	return report
}

func (p *CPUSetTopologyPlugin) detectTopLevelBridgeCgroups(
	ctx context.Context,
	nonReclaim, reclaim machine.CPUSet,
) ([]string, error) {
	children, err := p.cgroup.ListChildren(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list root cgroup children: %w", err)
	}
	var bridges []string
	for _, child := range children {
		rel := strings.Trim(child, "/")
		if rel == "" {
			continue
		}
		rawLB, err := p.cgroup.ReadCgroupFile(ctx, rel, "cpuset.sched_load_balance")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read cpuset.sched_load_balance for %q: %w", rel, err)
		}
		if strings.TrimSpace(string(rawLB)) != "1" {
			continue
		}
		cpus, err := p.cgroup.ReadCPUSet(ctx, rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read cpuset.cpus for %q: %w", rel, err)
		}
		if !cpus.Intersection(nonReclaim).IsEmpty() && !cpus.Intersection(reclaim).IsEmpty() {
			bridges = append(bridges, rel)
		}
	}
	sort.Strings(bridges)
	return bridges, nil
}

// observeSchedDomainIsolation emits read-only kernel ground-truth metrics so
// merged sched_domains and unmanaged top-level cgroup v1 bridge directories
// alert even when the plugin's own DAG reports status=success. It never returns
// an error and must not affect PeriodicalHandler reconciliation.
func (p *CPUSetTopologyPlugin) observeSchedDomainIsolation(
	ctx context.Context,
	in bulkheadapi.PeriodicalHandlerContext,
	cgVersion cgroupclient.CgroupVersion,
) {
	if in.Emitter == nil || !in.AppliedViewValidForPeriodical || in.AppliedView == nil {
		return
	}
	nonReclaim := in.AppliedView.NonReclaimPool
	reclaim := in.AppliedView.ReclaimEffective
	if nonReclaim.IsEmpty() || reclaim.IsEmpty() {
		return
	}

	versionLabel := cgroupVersionMetricLabel(cgVersion)
	readSchedStat := p.readSchedStat
	if readSchedStat == nil {
		readSchedStat = func() ([]byte, error) {
			return os.ReadFile(defaultProcSchedStatPath)
		}
	}

	schedStatData, err := readSchedStat()
	if err == nil {
		var topDomains map[int]machine.CPUSet
		topDomains, err = parseSchedStatTopDomains(schedStatData)
		if err == nil {
			report := evaluateSchedDomainIsolation(topDomains, nonReclaim, reclaim)
			if report.TrackedCPUsObserved == 0 {
				err = fmt.Errorf("no tracked CPUs observed in schedstat")
			} else {
				mergedVal := int64(0)
				reason := "none"
				if report.Merged {
					mergedVal = 1
					reason = "merged_domain"
					general.Warningf(
						"cpuset_topology: kernel sched_domain merges non_reclaim and reclaim partitions cgroup_version=%s top_partitions=%d non_reclaim_cpus=%d reclaim_cpus=%d",
						versionLabel, report.TopPartitions, report.OverlapNonReclaimCPUs.Size(), report.OverlapReclaimCPUs.Size(),
					)
				}
				_ = in.Emitter.StoreInt64(metricBulkheadSchedDomainMerged, mergedVal, metrics.MetricTypeNameRaw,
					metrics.MetricTag{Key: "cgroup_version", Val: versionLabel},
					metrics.MetricTag{Key: "reason", Val: reason},
				)
				_ = in.Emitter.StoreInt64(metricBulkheadSchedDomainTopPartitions, int64(report.TopPartitions), metrics.MetricTypeNameRaw,
					metrics.MetricTag{Key: "cgroup_version", Val: versionLabel},
					metrics.MetricTag{Key: "status", Val: "ok"},
				)
			}
		}
	}
	if err != nil {
		general.InfofV(4, "cpuset_topology: failed to evaluate kernel sched_domain isolation: %v", err)
		_ = in.Emitter.StoreInt64(metricBulkheadSchedDomainMerged, 0, metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: "cgroup_version", Val: versionLabel},
			metrics.MetricTag{Key: "reason", Val: "read_error"},
		)
		_ = in.Emitter.StoreInt64(metricBulkheadSchedDomainTopPartitions, 0, metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: "cgroup_version", Val: versionLabel},
			metrics.MetricTag{Key: "status", Val: "read_error"},
		)
	}

	if cgVersion != cgroupclient.CgroupVersionV1 {
		return
	}
	bridges, bridgeErr := p.detectTopLevelBridgeCgroups(ctx, nonReclaim, reclaim)
	if bridgeErr != nil {
		general.InfofV(4, "cpuset_topology: failed to detect top-level cgroup v1 sched_domain bridges: %v", bridgeErr)
		_ = in.Emitter.StoreInt64(metricBulkheadTopLevelBridgeCgroups, 0, metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: "cgroup_version", Val: "v1"},
			metrics.MetricTag{Key: "status", Val: "read_error"},
		)
		return
	}
	_ = in.Emitter.StoreInt64(metricBulkheadTopLevelBridgeCgroups, int64(len(bridges)), metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "cgroup_version", Val: "v1"},
		metrics.MetricTag{Key: "status", Val: "ok"},
	)
	if len(bridges) > 0 {
		general.Warningf("cpuset_topology: top-level cgroup v1 sched_domain bridge detected count=%d rels=%v",
			len(bridges), bridges)
	}
}
