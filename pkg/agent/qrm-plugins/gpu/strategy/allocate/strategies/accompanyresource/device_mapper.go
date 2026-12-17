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

package accompanyresource

import (
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/strategy/allocate"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

// NUMAAffinityDeviceMapper caches healthy target devices sharing a NUMA node with each source device.
// Create one per hint request so all masks use the same topology snapshot.
type NUMAAffinityDeviceMapper struct {
	targetResource  string
	targetsBySource map[string]sets.String
}

func NewNUMAAffinityDeviceMapper(
	registry *machine.DeviceTopologyRegistry,
	sourceResource, targetResource string,
) (*NUMAAffinityDeviceMapper, error) {
	sourceTopology, err := registry.GetDeviceTopology(sourceResource)
	if err != nil {
		return nil, err
	}
	targetTopology, err := registry.GetDeviceTopology(targetResource)
	if err != nil {
		return nil, err
	}

	targetNodes := make(map[string]machine.CPUSet, len(targetTopology.Devices))
	for deviceID := range targetTopology.Devices {
		if healthy, _ := targetTopology.IsDeviceHealthy(deviceID); healthy {
			targetNodes[deviceID] = targetTopology.GetDeviceNUMANodes(deviceID)
		}
	}

	// Cache topology relationships, not ownership; the filter reads current allocation state.
	targetsBySource := make(map[string]sets.String, len(sourceTopology.Devices))
	for sourceID := range sourceTopology.Devices {
		sourceNodes := sourceTopology.GetDeviceNUMANodes(sourceID)
		targets := sets.NewString()
		for targetID, nodes := range targetNodes {
			if !sourceNodes.Intersection(nodes).IsEmpty() {
				targets.Insert(targetID)
			}
		}
		targetsBySource[sourceID] = targets
	}
	return &NUMAAffinityDeviceMapper{targetResource: targetResource, targetsBySource: targetsBySource}, nil
}

var _ allocate.DeviceMapper = &NUMAAffinityDeviceMapper{}

func (m *NUMAAffinityDeviceMapper) TargetResourceName() string {
	return m.targetResource
}

// MapToTargetDevices returns healthy same-NUMA targets. It does not reserve them or resolve binding affinity.
func (m *NUMAAffinityDeviceMapper) MapToTargetDevices(_ *allocate.AllocationContext, sourceDevices []string) ([]string, error) {
	targetDevices := sets.NewString()
	for _, deviceID := range sourceDevices {
		for targetID := range m.targetsBySource[deviceID] {
			targetDevices.Insert(targetID)
		}
	}
	return targetDevices.List(), nil
}

// FilterSourceDevices retains source candidates with an eligible target, preserving their order.
// Shared targets added by the filter cannot reintroduce previously filtered source devices.
func (m *NUMAAffinityDeviceMapper) FilterSourceDevices(
	_ *allocate.AllocationContext,
	sourceDevices, eligibleTargetDevices []string,
) ([]string, error) {
	eligibleTargets := sets.NewString(eligibleTargetDevices...)
	var result []string
	for _, deviceID := range sourceDevices {
		for targetID := range m.targetsBySource[deviceID] {
			if eligibleTargets.Has(targetID) {
				result = append(result, deviceID)
				break
			}
		}
	}
	return result, nil
}
