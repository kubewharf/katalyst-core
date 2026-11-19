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

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	cpuconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/consts"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// to compatible with checkpoint checksum calculation,
// we should make guarantees below in checkpoint properties assignment
// 1. resource.Quantity use resource.MustParse("0") to initialize, not to use resource.Quantity{}
// 2. CPUSet use NewCPUSet(...) to initialize, not to use CPUSet{}
// 3. not use omitempty in map property and must make new map to do initialization

type AllocationInfo struct {
	commonstate.AllocationMeta `json:",inline"`

	RampUp bool `json:"ramp_up,omitempty"`

	AllocationResult         machine.CPUSet `json:"allocation_result,omitempty"`
	OriginalAllocationResult machine.CPUSet `json:"original_allocation_result,omitempty"`

	// key by numa node id, value is assignment for the pod in corresponding NUMA node
	TopologyAwareAssignments map[int]machine.CPUSet `json:"topology_aware_assignments"`
	// key by numa node id, value is assignment for the pod in corresponding NUMA node
	OriginalTopologyAwareAssignments map[int]machine.CPUSet `json:"original_topology_aware_assignments"`
	// for ramp up calculation. notice we don't use time.Time type here to avid checksum corruption.
	InitTimestamp string `json:"init_timestamp"`

	RequestQuantity float64 `json:"request_quantity,omitempty"`
}

type (
	ContainerEntries map[string]*AllocationInfo  // Keyed by containerName.
	PodEntries       map[string]ContainerEntries // Keyed by podUID.
)

type ResourcePackageState struct {
	Attributes   map[string]string `json:"attributes,omitempty"`
	PinnedCPUSet machine.CPUSet    `json:"pinned_cpuset,omitempty"`
}

func (r *ResourcePackageState) GetAttributes() map[string]string {
	if r == nil {
		return nil
	}
	return r.Attributes
}

func (r *ResourcePackageState) GetPinnedCPUSet() machine.CPUSet {
	if r == nil {
		return machine.NewCPUSet()
	}
	return r.PinnedCPUSet
}

func (r *ResourcePackageState) Clone() *ResourcePackageState {
	if r == nil {
		return nil
	}
	clone := &ResourcePackageState{
		PinnedCPUSet: r.PinnedCPUSet.Clone(),
	}
	if r.Attributes != nil {
		clone.Attributes = make(map[string]string, len(r.Attributes))
		for k, v := range r.Attributes {
			clone.Attributes[k] = v
		}
	}
	return clone
}

// Equals checks if two ResourcePackageState are equal.
func (r *ResourcePackageState) Equals(other *ResourcePackageState) bool {
	if r == other {
		return true
	}
	if r == nil || other == nil {
		return false
	}
	if !r.PinnedCPUSet.Equals(other.PinnedCPUSet) {
		return false
	}
	if len(r.Attributes) != len(other.Attributes) {
		return false
	}
	for k, v := range r.Attributes {
		if otherV, ok := other.Attributes[k]; !ok || v != otherV {
			return false
		}
	}
	return true
}

type NUMANodeState struct {
	// equals to allocatable cpuset subtracting original allocation result of dedicated_cores with NUMA binding
	DefaultCPUSet machine.CPUSet `json:"default_cpuset,omitempty"`
	// equals to original allocation result of dedicated_cores with NUMA binding
	AllocatedCPUSet machine.CPUSet `json:"allocated_cpuset,omitempty"`
	// equals to a map of resource package name to resource package state if the resource package's
	// config has set `pinnedCPUSet` to `true`.
	ResourcePackageStates map[string]*ResourcePackageState `json:"resource_package_states,omitempty"`

	PodEntries PodEntries `json:"pod_entries"`
	// pre-occupation pod entries which is for pod needs pre-occupation
	PreOccPodEntries PodEntries `json:"pre_occ_pod_entries"`
}

type NUMANodeMap map[int]*NUMANodeState // keyed by numa node id

// RampUpReclaimDomains resolves the set of reclaim domains this allocation belongs to.
//
//   - non-NUMA-binding allocation maps to the global domain (FakedNUMAID);
//   - a NUMA-binding allocation placed on a single real NUMA maps to that NUMA,
//     cross checked against the NUMA hint annotation when one is present;
//   - a dedicated NUMA-binding allocation distributed across several NUMAs maps
//     to every NUMA it is placed on (dedicated cores may legitimately span
//     NUMAs); a shared NUMA-binding allocation spanning multiple NUMAs is
//     ambiguous and fails closed.
//
// A NUMA-binding allocation that has not been materialized yet (no
// TopologyAwareAssignments, e.g. an entering request being placed) resolves
// from its explicit NUMA hint; a committed allocation with neither placement
// nor a hint is inconsistent and fails closed. Any other missing or ambiguous
// domain fails closed with an error rather than collapsing to node-global.
func (ai *AllocationInfo) RampUpReclaimDomains(topology *machine.CPUTopology) (sets.Int, error) {
	if ai == nil {
		return nil, fmt.Errorf("RampUpReclaimDomains got nil allocationInfo")
	}

	// non-binding shared ramp-up always belongs to the global domain.
	if !ai.CheckNUMABinding() {
		return sets.NewInt(commonstate.FakedNUMAID), nil
	}

	if topology == nil {
		return nil, fmt.Errorf("cannot resolve binding ramp-up reclaim domain without topology")
	}

	placementNUMASet := ai.GetAllocationResultNUMASet()
	if placementNUMASet.IsEmpty() {
		// The allocation has not been materialized yet. If it carries an
		// explicit NUMA hint, that is its intended reclaim domain; otherwise
		// the committed state is inconsistent and we fail closed.
		if !ai.CheckActualNUMABinding() {
			return nil, fmt.Errorf(
				"missing ramp-up domain: numa-binding ramp-up allocation %s/%s/%s has no TopologyAwareAssignments and no NUMA hint",
				ai.PodNamespace, ai.PodName, ai.ContainerName)
		}
		hintNUMA, err := ai.GetSpecifiedNUMABindingNUMAID()
		if err != nil {
			return nil, fmt.Errorf(
				"ambiguous ramp-up domain: numa-binding ramp-up allocation %s/%s/%s has unparseable NUMA hint: %v",
				ai.PodNamespace, ai.PodName, ai.ContainerName, err)
		}
		if hintNUMA == commonstate.FakedNUMAID || !topology.CPUDetails.NUMANodes().Contains(hintNUMA) {
			return nil, fmt.Errorf(
				"out-of-range ramp-up domain: numa-binding ramp-up allocation %s/%s/%s has NUMA hint %d which is not in topology",
				ai.PodNamespace, ai.PodName, ai.ContainerName, hintNUMA)
		}
		// Fallback: a committed ramp-up allocation should carry TopologyAwareAssignments.
		// Resolving its domain from the NUMA hint alone indicates the committed state is
		// inconsistent; log it so state corruption is observable rather than silent.
		klog.Warningf("ramp-up reclaim domain resolved from NUMA hint for allocation %s/%s/%s (no TopologyAwareAssignments): committed state may be inconsistent",
			ai.PodNamespace, ai.PodName, ai.ContainerName)
		return sets.NewInt(hintNUMA), nil
	}

	// A dedicated NUMA-binding allocation may legitimately span multiple NUMAs
	// (distributed evenly across NUMA nodes); every placement NUMA is its own
	// reclaim domain. A shared NUMA-binding allocation spanning NUMAs is
	// ambiguous: shared cores are pinned to a single NUMA by their pool.
	if placementNUMASet.Size() > 1 {
		if !ai.CheckDedicatedNUMABinding() {
			return nil, fmt.Errorf(
				"ambiguous ramp-up domain: shared numa-binding ramp-up allocation %s/%s/%s spans NUMAs %s, expected exactly one",
				ai.PodNamespace, ai.PodName, ai.ContainerName, placementNUMASet.String())
		}
		if hint := ai.Annotations[cpuconsts.CPUStateAnnotationKeyNUMAHint]; hint != "" {
			hintNUMAs, err := commonstate.ParseNUMAHint(hint)
			if err != nil || hintNUMAs.IsEmpty() {
				return nil, fmt.Errorf("invalid distributed ramp-up NUMA hint %q: %v", hint, err)
			}
			if !hintNUMAs.IsSubsetOf(topology.CPUDetails.NUMANodes()) {
				return nil, fmt.Errorf("distributed ramp-up NUMA hint %q is not in topology", hint)
			}
		}
		domains := sets.NewInt()
		for _, numaID := range placementNUMASet.ToSliceNoSortInt() {
			if !topology.CPUDetails.NUMANodes().Contains(numaID) {
				return nil, fmt.Errorf(
					"out-of-range ramp-up domain: dedicated numa-binding ramp-up allocation %s/%s/%s placed on NUMA %d which is not in topology",
					ai.PodNamespace, ai.PodName, ai.ContainerName, numaID)
			}
			domains.Insert(numaID)
		}
		return domains, nil
	}

	placementNUMA := placementNUMASet.ToSliceNoSortInt()[0]
	if !topology.CPUDetails.NUMANodes().Contains(placementNUMA) {
		return nil, fmt.Errorf(
			"out-of-range ramp-up domain: numa-binding ramp-up allocation %s/%s/%s placed on NUMA %d which is not in topology",
			ai.PodNamespace, ai.PodName, ai.ContainerName, placementNUMA)
	}

	// when an explicit NUMA hint is present it must agree with the placement,
	// otherwise the domain is ambiguous and we fail closed.
	if ai.CheckActualNUMABinding() {
		hintNUMA, err := ai.GetSpecifiedNUMABindingNUMAID()
		if err != nil {
			return nil, fmt.Errorf(
				"ambiguous ramp-up domain: numa-binding ramp-up allocation %s/%s/%s has unparseable NUMA hint: %v",
				ai.PodNamespace, ai.PodName, ai.ContainerName, err)
		}
		if hintNUMA != placementNUMA {
			return nil, fmt.Errorf(
				"ambiguous ramp-up domain: numa-binding ramp-up allocation %s/%s/%s placed on NUMA %d but NUMA hint indicates %d",
				ai.PodNamespace, ai.PodName, ai.ContainerName, placementNUMA, hintNUMA)
		}
	}

	return sets.NewInt(placementNUMA), nil
}

func (ai *AllocationInfo) Clone() *AllocationInfo {
	if ai == nil {
		return nil
	}

	clone := &AllocationInfo{
		AllocationMeta:           *ai.AllocationMeta.Clone(),
		RampUp:                   ai.RampUp,
		AllocationResult:         ai.AllocationResult.Clone(),
		OriginalAllocationResult: ai.OriginalAllocationResult.Clone(),
		InitTimestamp:            ai.InitTimestamp,
		RequestQuantity:          ai.RequestQuantity,
	}

	if ai.TopologyAwareAssignments != nil {
		clone.TopologyAwareAssignments = make(map[int]machine.CPUSet)

		for node, cpus := range ai.TopologyAwareAssignments {
			clone.TopologyAwareAssignments[node] = cpus.Clone()
		}
	}

	if ai.OriginalTopologyAwareAssignments != nil {
		clone.OriginalTopologyAwareAssignments = make(map[int]machine.CPUSet)

		for node, cpus := range ai.OriginalTopologyAwareAssignments {
			clone.OriginalTopologyAwareAssignments[node] = cpus.Clone()
		}
	}

	return clone
}

func (ai *AllocationInfo) String() string {
	if ai == nil {
		return ""
	}

	contentBytes, err := json.Marshal(ai)
	if err != nil {
		klog.Errorf("[AllocationInfo.String] marshal AllocationInfo failed with error: %v", err)
		return ""
	}
	return string(contentBytes)
}

// GetAllocationResultNUMASet returns numaSet parsed from TopologyAwareAssignments
func (ai *AllocationInfo) GetAllocationResultNUMASet() machine.CPUSet {
	if ai == nil {
		return machine.NewCPUSet()
	}

	numaSet := machine.NewCPUSet()
	for numaNode, cset := range ai.TopologyAwareAssignments {
		if numaNode < 0 {
			general.Errorf("%s/%s/%s TopologyAwareAssignments got negtive NUMA: %d",
				ai.PodNamespace, ai.PodName, ai.ContainerName, numaNode)
			continue
		}
		if cset.Size() > 0 {
			numaSet.Add(numaNode)
		}
	}

	return numaSet
}

func (ai *AllocationInfo) GetPodAggregatedRequest() (float64, bool) {
	if ai == nil ||
		ai.Annotations == nil {
		return 0, false
	}
	value, ok := ai.Annotations[apiconsts.PodAnnotationAggregatedRequestsKey]
	if !ok {
		return 0, false
	}
	var resourceList v1.ResourceList
	if err := json.Unmarshal([]byte(value), &resourceList); err != nil {
		general.Errorf("failed to unmarshal pod aggregated request list: %q", err)
		return 0, false
	}

	return float64(resourceList.Cpu().MilliValue()) / 1000, true
}

// IsPoolEntry returns true if this entry is for a pool;
// otherwise, this entry is for a container entity.
func (ce ContainerEntries) IsPoolEntry() bool {
	if len(ce) == 0 {
		return false
	}
	return len(ce) == 1 && ce[commonstate.FakedContainerName] != nil
}

func (ce ContainerEntries) GetPoolEntry() *AllocationInfo {
	if !ce.IsPoolEntry() {
		return nil
	}
	return ce[commonstate.FakedContainerName]
}

// GetMainContainerEntry returns the main container entry in pod container entries
func (ce ContainerEntries) GetMainContainerEntry() *AllocationInfo {
	var mainContainerEntry *AllocationInfo

	for _, siblingEntry := range ce {
		if siblingEntry != nil && siblingEntry.CheckMainContainer() {
			mainContainerEntry = siblingEntry
			break
		}
	}

	return mainContainerEntry
}

// GetMainContainerPoolName returns the main container owner pool name in pod container entries
func (ce ContainerEntries) GetMainContainerPoolName() string {
	mainContainerEntry := ce.GetMainContainerEntry()
	if mainContainerEntry == nil {
		return commonstate.EmptyOwnerPoolName
	}

	return mainContainerEntry.GetOwnerPoolName()
}

func (pe PodEntries) Clone() PodEntries {
	if pe == nil {
		return nil
	}

	clone := make(PodEntries)
	for podUID, containerEntries := range pe {
		if containerEntries == nil {
			continue
		}

		clone[podUID] = make(ContainerEntries)
		for containerName, allocationInfo := range containerEntries {
			if allocationInfo == nil {
				continue
			}
			clone[podUID][containerName] = allocationInfo.Clone()
		}
	}
	return clone
}

func (pe PodEntries) String() string {
	if pe == nil {
		return ""
	}

	contentBytes, err := json.Marshal(pe)
	if err != nil {
		klog.Errorf("[PodEntries.String] marshal PodEntries failed with error: %v", err)
		return ""
	}
	return string(contentBytes)
}

// CheckPoolEmpty returns true if the given pool doesn't exist
func (pe PodEntries) CheckPoolEmpty(poolName string) bool {
	return pe[poolName][commonstate.FakedContainerName] == nil ||
		pe[poolName][commonstate.FakedContainerName].AllocationResult.IsEmpty()
}

// GetCPUSetForPool returns cpuset that belongs to the given pool
func (pe PodEntries) GetCPUSetForPool(poolName string) (machine.CPUSet, error) {
	if pe == nil {
		return machine.NewCPUSet(), fmt.Errorf("GetCPUSetForPool from nil podEntries")
	}

	if !pe[poolName].IsPoolEntry() {
		return machine.NewCPUSet(), fmt.Errorf(commonstate.PoolNotFoundErrMsg)
	}
	return pe[poolName][commonstate.FakedContainerName].AllocationResult.Clone(), nil
}

// GetFilteredPoolsCPUSet returns a mapping of pools for all of them (except for those skipped ones)
func (pe PodEntries) GetFilteredPoolsCPUSet(ignorePools sets.String) machine.CPUSet {
	ret := machine.NewCPUSet()
	if pe == nil {
		return ret
	}

	for poolName, entries := range pe {
		allocationInfo := entries.GetPoolEntry()
		if allocationInfo != nil && !ignorePools.Has(poolName) {
			ret = ret.Union(allocationInfo.AllocationResult.Clone())
		}
	}
	return ret
}

// GetFilteredPoolsCPUSetMap returns a mapping of pools for all of them (except for those filtered out by the filter)
func (pe PodEntries) GetFilteredPoolsCPUSetMap(filter ...func(name string) bool) (map[string]map[int]machine.CPUSet, error) {
	ret := make(map[string]map[int]machine.CPUSet)
	if pe == nil {
		return ret, nil
	}

	for poolName, entries := range pe {
		filterOut := false
		for _, f := range filter {
			if f(poolName) {
				filterOut = true
				break
			}
		}
		if filterOut {
			continue
		}

		allocationInfo := entries.GetPoolEntry()
		if allocationInfo != nil {
			cset := allocationInfo.AllocationResult.Clone()

			// pool entry containing SharedNUMABinding containers also has SharedNUMABinding declarations,
			// it's also applicable to isolation pools for SharedNUMABinding containers.
			// it helps us to differentiate them from non-binding share cores pools when getting targetNUMAID for the pool.
			if allocationInfo.CheckSharedNUMABinding() {
				// pool for numa_binding shared_cores containers

				numaSet := allocationInfo.GetAllocationResultNUMASet()
				numaSetSize := numaSet.Size()

				if numaSetSize == 0 {
					return nil, fmt.Errorf("empty numaSet for pool: %s, cset: %s", poolName, cset.String())
				} else if numaSetSize == 1 {
					ret[poolName] = make(map[int]machine.CPUSet)
					targetNUMAID := numaSet.ToSliceInt()[0]

					if targetNUMAID < 0 {
						return nil, fmt.Errorf("pool: %s has invalid NUMA: %d",
							poolName, targetNUMAID)
					}

					ret[poolName][targetNUMAID] = cset
				} else {
					return nil, fmt.Errorf("pool: %s for numa_binding shared_cores cross NUMAs: %s cset: %s",
						poolName, numaSet.String(), cset.String())
				}
			} else {
				// pool for shared_cores without numa_binding containers
				ret[poolName] = make(map[int]machine.CPUSet)
				ret[poolName][commonstate.FakedNUMAID] = cset
			}
		}
	}

	return ret, nil
}

// GetFilteredPodEntries filter out PodEntries according to the given filter logic
func (pe PodEntries) GetFilteredPodEntries(filter func(ai *AllocationInfo) bool) PodEntries {
	filteredEntries := make(PodEntries)
	for podUID, containerEntries := range pe {
		if containerEntries.IsPoolEntry() {
			continue
		}

		for containerName, allocationInfo := range containerEntries {
			if allocationInfo != nil && filter(allocationInfo) {
				if filteredEntries[podUID] == nil {
					filteredEntries[podUID] = make(ContainerEntries)
				}
				filteredEntries[podUID][containerName] = allocationInfo.Clone()
			}
		}
	}
	return filteredEntries
}

// SteadyExclusiveNUMAs returns the NUMA ids wholly owned by a committed
// steady-state (RampUp=false) NUMA-exclusive DNB allocation, regardless of the
// pod's reclaimability. Such a NUMA's partition is already finalized: once a
// NUMA-exclusive DNB leaves ramp-up its reclaim domain collapses to the steady
// reserve (ResolvePerNUMAReservedForReclaim, e.g. two CPUs), which is
// independent of InitialRampUpReclaimCPUSetRatio and therefore smaller than the
// ratio-derived ramp-up hard-partition target for both reclaimable and
// non-reclaimable pods. Every hard-partition reclaim enforcement site (ramp-up
// floor derivation, the bulkhead precommit validator, and the advisor
// block-plan validator) must skip these NUMAs, otherwise it re-imposes the
// node-level ramp-up target on the finalized reserve and fails admission closed
// for every other ramp-up QoS on the node. Reclaimability is deliberately not
// consulted here: gating on PodEnableReclaim would leave a reclaimable steady
// exclusive NUMA exposed to the same false minimum/imbalance rejection.
func (pe PodEntries) SteadyExclusiveNUMAs(topology *machine.CPUTopology) sets.Int {
	steadyNUMAs := sets.NewInt()
	if topology == nil {
		return steadyNUMAs
	}
	for _, containerEntries := range pe {
		if containerEntries.IsPoolEntry() {
			continue
		}
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil ||
				allocationInfo.RampUp ||
				!allocationInfo.CheckDedicatedNUMABindingNUMAExclusive() {
				continue
			}
			for numaID := range allocationInfo.TopologyAwareAssignments {
				steadyNUMAs.Insert(numaID)
			}
			if len(allocationInfo.TopologyAwareAssignments) == 0 {
				for _, numaID := range topology.CPUDetails.NUMANodes().ToSliceNoSortInt() {
					if !allocationInfo.AllocationResult.Intersection(
						topology.CPUDetails.CPUsInNUMANodes(numaID)).IsEmpty() {
						steadyNUMAs.Insert(numaID)
					}
				}
			}
		}
	}
	return steadyNUMAs
}

func (ns *NUMANodeState) Clone() *NUMANodeState {
	if ns == nil {
		return nil
	}

	clone := &NUMANodeState{
		DefaultCPUSet:    ns.DefaultCPUSet.Clone(),
		AllocatedCPUSet:  ns.AllocatedCPUSet.Clone(),
		PodEntries:       ns.PodEntries.Clone(),
		PreOccPodEntries: ns.PreOccPodEntries.Clone(),
	}

	if ns.ResourcePackageStates != nil {
		clone.ResourcePackageStates = make(map[string]*ResourcePackageState)

		for pkgName, state := range ns.ResourcePackageStates {
			clone.ResourcePackageStates[pkgName] = state.Clone()
		}
	}

	return clone
}

// GetAvailableCPUSet returns available cpuset in this numa
func (ns *NUMANodeState) GetAvailableCPUSet(reservedCPUs machine.CPUSet) machine.CPUSet {
	if ns == nil {
		return machine.NewCPUSet()
	}
	return ns.DefaultCPUSet.Difference(reservedCPUs)
}

// GetAvailableCPUQuantity calculates available quantity by allocatable - sum(requested)
// It's used when allocating CPUs for shared_cores with numa_binding containers,
// since pool size may be adjusted, and DefaultCPUSet & AllocatedCPUSet are calculated by pool size,
// we should use allocationInfo.RequestQuantity to calculate available cpu quantity for candidate shared_cores with numa_binding container.
func (ns *NUMANodeState) GetAvailableCPUQuantity(reservedCPUs machine.CPUSet) float64 {
	if ns == nil {
		return 0
	}

	allocatableQuantity := ns.GetFilteredDefaultCPUSet(nil, nil).Difference(reservedCPUs).Size()
	var preciseAllocatedQuantity float64 = 0

	for _, containerEntries := range ns.PodEntries {
		if containerEntries.IsPoolEntry() {
			continue
		}

		// if there is pod aggregated resource key in main container annotations, use pod aggregated resource instead.
		mainContainerEntry := containerEntries.GetMainContainerEntry()
		if mainContainerEntry == nil || !mainContainerEntry.CheckSharedNUMABinding() {
			continue
		}

		aggregatedPodResource, ok := mainContainerEntry.GetPodAggregatedRequest()
		if ok {
			preciseAllocatedQuantity += aggregatedPodResource
			continue
		}

		// calc pod aggregated resource request by container entries.
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil || !allocationInfo.CheckSharedNUMABinding() {
				continue
			}

			preciseAllocatedQuantity += allocationInfo.RequestQuantity
		}
	}

	return general.MaxFloat64(float64(allocatableQuantity)-preciseAllocatedQuantity, 0)
}

func (ns *NUMANodeState) GetAvailableReclaimCPUQuantity(allocatableQuantity float64) float64 {
	if ns == nil {
		return 0
	}

	var allocatedQuantity float64 = 0
	for _, containerEntries := range ns.PodEntries {
		if containerEntries.IsPoolEntry() {
			continue
		}

		// if there is pod aggregated resource key in main container annotations, use pod aggregated resource instead.
		mainContainerEntry := containerEntries.GetMainContainerEntry()
		if mainContainerEntry == nil || !mainContainerEntry.CheckReclaimedActualNUMABinding() {
			continue
		}

		aggregatedPodResource, ok := mainContainerEntry.GetPodAggregatedRequest()
		if ok {
			allocatedQuantity += aggregatedPodResource
			continue
		}

		// calc pod aggregated resource request by container entries.
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil || !allocationInfo.CheckReclaimedActualNUMABinding() {
				continue
			}

			allocatedQuantity += allocationInfo.RequestQuantity
		}
	}

	return general.MaxFloat64(allocatableQuantity-allocatedQuantity, 0)
}

// GetFilteredDefaultCPUSet returns default cpuset in this numa, along with the filter functions
// default cpuset equals to allocatable cpuset subtracting original allocation result of dedicated_cores with NUMA binding
func (ns *NUMANodeState) GetFilteredDefaultCPUSet(excludeEntry, excludeWholeNUMA func(ai *AllocationInfo) bool) machine.CPUSet {
	if ns == nil {
		return machine.NewCPUSet()
	}

	res := ns.DefaultCPUSet.Clone()
	for _, containerEntries := range ns.PodEntries {
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil {
				continue
			}
			if excludeWholeNUMA != nil && excludeWholeNUMA(allocationInfo) {
				return machine.NewCPUSet()
			} else if excludeEntry != nil && excludeEntry(allocationInfo) {
				res = res.Difference(allocationInfo.AllocationResult)
			}
		}
	}
	return res
}

// ExistMatchedAllocationInfo returns true if the stated predicate holds true for some pods of this numa else it returns false.
func (ns *NUMANodeState) ExistMatchedAllocationInfo(f func(ai *AllocationInfo) bool) bool {
	for _, containerEntries := range ns.PodEntries {
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil {
				continue
			}
			if f(allocationInfo) {
				return true
			}
		}
	}

	return false
}

// ExistMatchedAllocationInfoWithAnnotations returns true if the stated predicate (with annotations of candidate)
// holds true for some pods of this numa else it returns false.
func (ns *NUMANodeState) ExistMatchedAllocationInfoWithAnnotations(
	f func(ai *AllocationInfo, annotations map[string]string) bool,
	annotations map[string]string,
) bool {
	for _, containerEntries := range ns.PodEntries {
		for _, allocationInfo := range containerEntries {
			if allocationInfo == nil {
				continue
			}
			if f(allocationInfo, annotations) {
				return true
			}
		}
	}

	return false
}

func (ns *NUMANodeState) SetAllocationInfo(podUID string, containerName string, allocationInfo *AllocationInfo) {
	if ns == nil {
		return
	}
	if allocationInfo == nil {
		general.Warningf("skip setting nil allocation info for pod %s container %s", podUID, containerName)
		return
	}

	if ns.PodEntries == nil {
		ns.PodEntries = make(PodEntries)
	}
	if _, ok := ns.PodEntries[podUID]; !ok {
		ns.PodEntries[podUID] = make(ContainerEntries)
	}

	ns.PodEntries[podUID][containerName] = allocationInfo.Clone()
}

func (ns *NUMANodeState) SetPreOccAllocationInfo(podUID string, containerName string, allocationInfo *AllocationInfo) {
	if ns == nil {
		return
	}
	if allocationInfo == nil {
		general.Warningf("skip setting nil pre-occupation allocation info for pod %s container %s", podUID, containerName)
		return
	}

	if ns.PreOccPodEntries == nil {
		ns.PreOccPodEntries = make(PodEntries)
	}

	if _, ok := ns.PreOccPodEntries[podUID]; !ok {
		// if there is pre-occupation pod entry, and the new pod is numa exclusive, clear all pre-occupation pod entries.
		if len(ns.PreOccPodEntries) > 0 && allocationInfo.CheckNumaExclusive() {
			ns.PreOccPodEntries = make(PodEntries)
		}
		ns.PreOccPodEntries[podUID] = make(ContainerEntries)
	}

	ns.PreOccPodEntries[podUID][containerName] = allocationInfo.Clone()
}

func (ns *NUMANodeState) DeletePreOccAllocationInfo(podUID string, containerName string) {
	if ns == nil {
		return
	}

	if _, ok := ns.PreOccPodEntries[podUID]; !ok {
		return
	}

	delete(ns.PreOccPodEntries[podUID], containerName)

	if len(ns.PreOccPodEntries[podUID]) == 0 {
		delete(ns.PreOccPodEntries, podUID)
	}
}

// GetDefaultCPUSet returns default cpuset in this node
func (nm NUMANodeMap) GetDefaultCPUSet() machine.CPUSet {
	res := machine.NewCPUSet()
	for _, numaNodeState := range nm {
		res = res.Union(numaNodeState.DefaultCPUSet)
	}
	return res
}

// GetNUMAResourcePackagePinnedCPUSet returns a map of numa id to resource package name to pinned cpuset if the resource package's
// config has set `pinnedCPUSet` to `true`.
func (nm NUMANodeMap) GetNUMAResourcePackagePinnedCPUSet() map[int]map[string]machine.CPUSet {
	numaResourcePackagePinnedCPUSet := make(map[int]map[string]machine.CPUSet)
	for numaID, numaNodeState := range nm {
		if _, ok := numaResourcePackagePinnedCPUSet[numaID]; !ok {
			numaResourcePackagePinnedCPUSet[numaID] = make(map[string]machine.CPUSet)
		}
		for resourcePackage, rpState := range numaNodeState.ResourcePackageStates {
			if rpState != nil && !rpState.PinnedCPUSet.IsEmpty() {
				numaResourcePackagePinnedCPUSet[numaID][resourcePackage] = numaResourcePackagePinnedCPUSet[numaID][resourcePackage].Union(rpState.PinnedCPUSet)
			}
		}
	}
	return numaResourcePackagePinnedCPUSet
}

// GetResourcePackagePinnedCPUSet returns a map of resource package name to pinned cpuset if the resource package's
// config has set `pinnedCPUSet` to `true`.
func (nm NUMANodeMap) GetResourcePackagePinnedCPUSet() map[string]machine.CPUSet {
	rpPinnedCPUSet := make(map[string]machine.CPUSet)
	for _, numaNodeState := range nm {
		for resourcePackage, rpState := range numaNodeState.ResourcePackageStates {
			if rpState != nil && !rpState.PinnedCPUSet.IsEmpty() {
				rpPinnedCPUSet[resourcePackage] = rpPinnedCPUSet[resourcePackage].Union(rpState.PinnedCPUSet)
			}
		}
	}
	return rpPinnedCPUSet
}

// GetNUMAResourcePackageStates returns a map of numa id to resource package name to resource package state
func (nm NUMANodeMap) GetNUMAResourcePackageStates() map[int]map[string]*ResourcePackageState {
	numaResourcePackageStates := make(map[int]map[string]*ResourcePackageState)
	for numaID, numaNodeState := range nm {
		if _, ok := numaResourcePackageStates[numaID]; !ok {
			numaResourcePackageStates[numaID] = make(map[string]*ResourcePackageState)
		}
		for resourcePackage, rpState := range numaNodeState.ResourcePackageStates {
			numaResourcePackageStates[numaID][resourcePackage] = rpState.Clone()
		}
	}
	return numaResourcePackageStates
}

// GetAvailableCPUSet returns available cpuset in this node
func (nm NUMANodeMap) GetAvailableCPUSet(reservedCPUs machine.CPUSet) machine.CPUSet {
	return nm.GetDefaultCPUSet().Difference(reservedCPUs)
}

// GetFilteredDefaultCPUSet returns default cpuset in this node, along with the filter functions
// default cpuset equals to allocatable cpuset subtracting original allocation result of dedicated_cores with NUMA binding
func (nm NUMANodeMap) GetFilteredDefaultCPUSet(excludeEntry, excludeWholeNUMA func(ai *AllocationInfo) bool) machine.CPUSet {
	res := machine.NewCPUSet()
	for _, numaNodeState := range nm {
		res = res.Union(numaNodeState.GetFilteredDefaultCPUSet(excludeEntry, excludeWholeNUMA))
	}
	return res
}

// GetFilteredAvailableCPUSet returns default cpuset in this node, along with the filter functions
// default cpuset equals to allocatable cpuset subtracting original allocation result of dedicated_cores with NUMA binding
func (nm NUMANodeMap) GetFilteredAvailableCPUSet(reservedCPUs machine.CPUSet,
	excludeEntry, excludeWholeNUMA func(ai *AllocationInfo) bool,
) machine.CPUSet {
	return nm.GetFilteredDefaultCPUSet(excludeEntry, excludeWholeNUMA).Difference(reservedCPUs)
}

// GetFilteredNUMASet return numa set except the numa which are excluded by the predicate.
func (nm NUMANodeMap) GetFilteredNUMASet(excludeNUMAPredicate func(ai *AllocationInfo) bool) machine.CPUSet {
	res := machine.NewCPUSet()
	for numaID, numaNodeState := range nm {
		if numaNodeState.ExistMatchedAllocationInfo(excludeNUMAPredicate) {
			continue
		}
		res.Add(numaID)
	}
	return res
}

// GetFilteredNUMASetWithAnnotations return numa set except the numa
// which are excluded by the predicate accepting AllocationInfo in the target NUMA and input annotations of candidate.
func (nm NUMANodeMap) GetFilteredNUMASetWithAnnotations(
	excludeNUMAPredicate func(ai *AllocationInfo, annotations map[string]string) bool,
	annotations map[string]string,
) machine.CPUSet {
	res := machine.NewCPUSet()
	for numaID, numaNodeState := range nm {
		if numaNodeState.ExistMatchedAllocationInfoWithAnnotations(excludeNUMAPredicate, annotations) {
			continue
		}
		res.Add(numaID)
	}
	return res
}

func (nm NUMANodeMap) Clone() NUMANodeMap {
	if nm == nil {
		return nil
	}

	clone := make(NUMANodeMap)
	for node, ns := range nm {
		clone[node] = ns.Clone()
	}
	return clone
}

func (nm NUMANodeMap) String() string {
	if nm == nil {
		return ""
	}

	contentBytes, err := json.Marshal(nm)
	if err != nil {
		klog.Errorf("[NUMANodeMap.String] marshal NUMANodeMap failed with error: %v", err)
		return ""
	}
	return string(contentBytes)
}

// cpuPluginStateData is a lock-free plain-field container that holds the
// non-topology portion of the cpu-plugin state. The in-memory cpuPluginState
// wraps it with an RWMutex and clones on every getter. Grouping the fields into
// a single value makes it trivial to deep-copy the whole set in one place.
type cpuPluginStateData struct {
	podEntries                                 PodEntries
	machineState                               NUMANodeMap
	numaHeadroom                               map[int]float64
	allowSharedCoresOverlapReclaimedCores      bool
	disableDedicatedCoresOverlapReclaimedCores bool
	revision                                   uint64
	writeGate                                  WriteGate
}

// Clone deep-copies every field of cpuPluginStateData. The caller receives a
// fresh, fully-owned copy that is safe to hand off to another goroutine
// without extra synchronization.
func (d *cpuPluginStateData) Clone() cpuPluginStateData {
	if d == nil {
		return cpuPluginStateData{}
	}
	return cpuPluginStateData{
		podEntries:                            d.podEntries.Clone(),
		machineState:                          d.machineState.Clone(),
		numaHeadroom:                          general.DeepCopyIntToFloat64Map(d.numaHeadroom),
		allowSharedCoresOverlapReclaimedCores: d.allowSharedCoresOverlapReclaimedCores,
		disableDedicatedCoresOverlapReclaimedCores: d.disableDedicatedCoresOverlapReclaimedCores,
		revision: d.revision,
	}
}

// GetMachineState returns the raw machine-state reference held by the data
// container. Callers that need a mutable copy must Clone() it themselves.
func (d *cpuPluginStateData) GetMachineState() NUMANodeMap {
	if d == nil {
		return nil
	}
	return d.machineState
}

// GetNUMAHeadroom returns the raw NUMA-headroom map reference.
func (d *cpuPluginStateData) GetNUMAHeadroom() map[int]float64 {
	if d == nil {
		return nil
	}
	return d.numaHeadroom
}

// GetPodEntries returns the raw pod-entries reference.
func (d *cpuPluginStateData) GetPodEntries() PodEntries {
	if d == nil {
		return nil
	}
	return d.podEntries
}

// GetAllocationInfo looks up an allocation for the given pod/container using
// the raw pod-entries map.
func (d *cpuPluginStateData) GetAllocationInfo(podUID string, containerName string) *AllocationInfo {
	if d == nil {
		return nil
	}
	if entries, ok := d.podEntries[podUID]; ok {
		return entries[containerName]
	}
	return nil
}

// GetAllowSharedCoresOverlapReclaimedCores returns the flag value.
func (d *cpuPluginStateData) GetAllowSharedCoresOverlapReclaimedCores() bool {
	if d == nil {
		return false
	}
	return d.allowSharedCoresOverlapReclaimedCores
}

// GetDisableDedicatedCoresOverlapReclaimedCores returns the flag value.
func (d *cpuPluginStateData) GetDisableDedicatedCoresOverlapReclaimedCores() bool {
	if d == nil {
		return false
	}
	return d.disableDedicatedCoresOverlapReclaimedCores
}

func (d *cpuPluginStateData) GetRevision() uint64 {
	if d == nil {
		return 0
	}
	return d.revision
}

// AllocationStateSnapshot is a fully-owned read view of one allocation
// generation, including the overlap policy used to interpret its CPU sets.
// NUMA headroom is auxiliary state and is not part of this view.
type AllocationStateSnapshot struct {
	PodEntries                                 PodEntries
	MachineState                               NUMANodeMap
	AllowSharedCoresOverlapReclaimedCores      bool
	DisableDedicatedCoresOverlapReclaimedCores bool
}

// reader is used to get information from local states
type reader interface {
	GetMachineState() NUMANodeMap
	GetNUMAHeadroom() map[int]float64
	GetPodEntries() PodEntries
	// GetAdvisorStateSnapshot returns entries, machine state, and revision from
	// one generation. The returned maps are independent clones owned by the caller.
	GetAdvisorStateSnapshot() (PodEntries, NUMANodeMap, uint64)
	// GetAllocationStateSnapshot also captures both overlap flags in that generation.
	GetAllocationStateSnapshot() (AllocationStateSnapshot, uint64)
	GetAllocationInfo(podUID string, containerName string) *AllocationInfo
	GetAllowSharedCoresOverlapReclaimedCores() bool
	GetDisableDedicatedCoresOverlapReclaimedCores() bool
	GetRevision() uint64
}

// WritePermit is an opaque, single-use capability for one gated state write.
// Callers can create a token, but only the installed WriteGate can bind and
// authorize it.
type WritePermit struct {
	consumed bool
}

func NewWritePermit() *WritePermit {
	return &WritePermit{}
}

// WriteGate may reject a state mutation before it changes memory or persistent
// state. The revision and operation identify the attempted write; permit is nil
// for ordinary writers.
type WriteGate func(revision uint64, operation string, permit *WritePermit) error

// writer is used to store information into local states,
// and it also provides functionality to maintain the local files
type writer interface {
	SetWritePermit(gate WriteGate)
	SetMachineState(numaNodeMap NUMANodeMap, persist bool) error
	SetNUMAHeadroom(numaHeadroom map[int]float64, persist bool) error
	SetPodEntries(podEntries PodEntries, writeThrough bool) error
	SetAllocationInfo(podUID string, containerName string, allocationInfo *AllocationInfo, persist bool) error
	SetAllowSharedCoresOverlapReclaimedCores(allowSharedCoresOverlapReclaimedCores, persist bool) error
	SetDisableDedicatedCoresOverlapReclaimedCores(disableDedicatedCoresOverlapReclaimedCores, persist bool) error
	Commit(StateUpdate, CommitOptions, ...*WritePermit) error

	Delete(podUID string, containerName string, persist bool) error
	ClearState() error
	StoreState() error
}

// StateUpdate replaces one complete allocation generation. Optional auxiliary
// fields are applied in the same commit; nil NUMAHeadroom preserves its value.
// This is an in-memory update contract, not a checkpoint serialization format.
type StateUpdate struct {
	PodEntries                                 PodEntries
	MachineState                               NUMANodeMap
	AllowSharedCoresOverlapReclaimedCores      bool
	DisableDedicatedCoresOverlapReclaimedCores bool
	NUMAHeadroom                               map[int]float64
}

// CommitOptions controls CAS and checkpoint persistence, never WAL execution.
// Nil ExpectedRevision means an unconditional commit; zero is a valid revision.
type CommitOptions struct {
	ExpectedRevision *uint64
	Persist          bool
}

// State interface provides methods for tracking and setting pod assignments
type State interface {
	ReadonlyState
	writer
}

// ReadonlyState interface only provides methods for tracking pod assignments
type ReadonlyState interface {
	reader
}

type GenerateMachineStateFromPodEntriesFunc func(topology *machine.CPUTopology, podEntries PodEntries, originMachineState NUMANodeMap) (NUMANodeMap, error)

var (
	ErrStaleStateRevision    = errors.New("stale cpu plugin state revision")
	ErrStateRevisionOverflow = errors.New("cpu plugin state revision overflow")

	readonlyStateLock sync.RWMutex
	readonlyState     ReadonlyState
)

// GetReadonlyState retrieves the readonlyState in a thread-safe manner.
// Returns an error if readonlyState is not set.
func GetReadonlyState() (ReadonlyState, error) {
	readonlyStateLock.RLock()
	defer readonlyStateLock.RUnlock()

	if readonlyState == nil {
		return nil, fmt.Errorf("readonlyState isn't set")
	}
	return readonlyState, nil
}

// SetReadonlyState updates the readonlyState in a thread-safe manner.
func SetReadonlyState(state ReadonlyState) {
	readonlyStateLock.Lock()
	defer readonlyStateLock.Unlock()

	readonlyState = state
}

var (
	readWriteStateLock sync.RWMutex
	readWriteState     State
)

// GetReadWriteState retrieves the readWriteState in a thread-safe manner.
// Returns an error if readWriteState is not set.
func GetReadWriteState() (State, error) {
	readWriteStateLock.RLock()
	defer readWriteStateLock.RUnlock()

	if readWriteState == nil {
		return nil, fmt.Errorf("readWriteState isn't set")
	}
	return readWriteState, nil
}

// SetReadWriteState updates the readWriteState in a thread-safe manner.
func SetReadWriteState(state State) {
	readWriteStateLock.Lock()
	defer readWriteStateLock.Unlock()

	readWriteState = state
}
