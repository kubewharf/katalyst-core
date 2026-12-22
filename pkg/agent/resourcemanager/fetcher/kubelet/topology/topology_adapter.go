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

package topology

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	info "github.com/google/cadvisor/info/v1"
	"github.com/pkg/errors"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	podresv1 "k8s.io/kubelet/pkg/apis/podresources/v1"
	resourceutil "k8s.io/kubernetes/pkg/api/v1/resource"

	nodev1alpha1 "github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-api/pkg/utils"
	cpuutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/util"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/helper"
	metaserverpod "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/util"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/kubelet/podresources"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

const (
	getTopologyZonesTimeout = 10 * time.Second

	syncMemoryBandwidthInterval = 3 * time.Minute
)

type CPUVendor string

const (
	CPUVendorAMD CPUVendor = "amd"
)

// NumaInfoGetter is to get numa info
type NumaInfoGetter func() ([]info.Node, error)

// PodResourcesFilter is to filter pod resources which does need to be reported
type PodResourcesFilter func(*v1.Pod, *podresv1.PodResources) (*podresv1.PodResources, error)

var oneQuantity = *resource.NewQuantity(1, resource.DecimalSI)

type topologyAdapterImpl struct {
	mutex     sync.Mutex
	client    podresv1.PodResourcesListerClient
	endpoints []string

	// qosConf is used to get pod qos configuration
	qosConf *generic.QoSConfiguration

	// agentConf is used to get reporter configuration
	agentConf *agent.AgentConfiguration

	// metaServer is used to fetch pod list to calculate numa allocation
	metaServer *metaserver.MetaServer

	// numaSocketZoneNodeMap map numa zone node => socket zone node
	numaSocketZoneNodeMap map[util.ZoneNode]util.ZoneNode

	// numaCacheGroupZoneNodeMap map numa zone node => cache group zone nodes
	numaCacheGroupZoneNodeMap map[util.ZoneNode][]util.ZoneNode

	// numaDistanceMap map the distance between a specified numa and other numa.
	numaDistanceMap map[int][]machine.NumaDistanceInfo

	// cacheGroupCPUsMap records the CPU list in the cache group.
	cacheGroupCPUsMap map[int]sets.Int

	// threadSiblingMap  records the mapping relationship between threads belonging to the same physical CPU.
	threadSiblingMap map[int]int

	// skipDeviceNames name of devices which will be skipped in getting numa allocatable and allocation
	skipDeviceNames sets.String

	// getClientFunc is func to get pod resources lister client
	getClientFunc podresources.GetClientFunc

	// podResourcesFilter is support to filter out pods or resources which no need report to cnr
	podResourcesFilter PodResourcesFilter

	// kubeletResourcePluginPaths is the path of kubelet resource plugin
	kubeletResourcePluginPaths []string

	// kubeletResourcePluginStateFile is the path of kubelet resource plugin checkpoint file
	kubeletResourcePluginStateFile string

	// resourceNameToZoneTypeMap is a map that stores the mapping relationship between resource names to zone types for device zones
	resourceNameToZoneTypeMap map[string]string

	// needValidationResources is the resources needed to be validated
	needValidationResources []string

	// numaMBWCapacityMap map numa id => memory bandwidth capacity
	numaMBWCapacityMap map[int]int64
	// numaMBWAllocatableMap map numa id => memory bandwidth allocatable
	numaMBWAllocatableMap map[int]int64

	// needAggregateReportingDevices is the devices needed to be aggregated reporting
	needAggregateReportingDevices []string

	// reservedCPUs is the cpus reserved
	reservedCPUs machine.CPUSet
}

// NewPodResourcesServerTopologyAdapter creates a topology adapter which uses pod resources server
func NewPodResourcesServerTopologyAdapter(metaServer *metaserver.MetaServer, conf *config.Configuration,
	endpoints []string, kubeletResourcePluginPaths []string, kubeletResourcePluginStateFile string, resourceNameToZoneTypeMap map[string]string,
	skipDeviceNames sets.String, numaInfoGetter NumaInfoGetter, podResourcesFilter PodResourcesFilter,
	getClientFunc podresources.GetClientFunc, needValidationResources []string,
) (Adapter, error) {
	numaInfo, err := numaInfoGetter()
	if err != nil {
		return nil, fmt.Errorf("failed to get numa info: %s", err)
	}

	// make sure all candidate kubelet resource plugin paths exist
	for _, path := range kubeletResourcePluginPaths {
		// ensure resource plugin path exists
		err = general.EnsureDirectory(path)
		if err != nil {
			return nil, errors.Wrapf(err, "ensure resource plugin path %s exists failed", path)
		}
	}

	numaSocketZoneNodeMap := util.GenerateNumaSocketZone(numaInfo)
	numaCacheGroupZoneNodeMap := util.GenerateNumaCacheGroupZone(numaInfo)

	allCPUs := machine.NewCPUSet()
	if metaServer.CPUTopology != nil {
		allCPUs = metaServer.CPUDetails.CPUs().Clone()
		general.Infof("get machine allCPUs: %v", allCPUs.String())
	}
	reservedCPUSet, err := cpuutil.GetCoresReservedForSystem(conf, metaServer, metaServer.KatalystMachineInfo, allCPUs)
	if err != nil {
		return nil, errors.Wrap(err, "get cores reserved for system failed")
	}

	adapter := &topologyAdapterImpl{
		endpoints:                      endpoints,
		kubeletResourcePluginPaths:     kubeletResourcePluginPaths,
		kubeletResourcePluginStateFile: kubeletResourcePluginStateFile,
		qosConf:                        conf.QoSConfiguration,
		agentConf:                      conf.AgentConfiguration,
		metaServer:                     metaServer,
		numaSocketZoneNodeMap:          numaSocketZoneNodeMap,
		numaCacheGroupZoneNodeMap:      numaCacheGroupZoneNodeMap,
		numaDistanceMap:                metaServer.NumaDistanceMap,
		cacheGroupCPUsMap:              machine.GetCacheGroupCPUs(metaServer.MachineInfo),
		threadSiblingMap:               machine.GetThreadSiblingInfo(metaServer.MachineInfo),
		skipDeviceNames:                skipDeviceNames,
		getClientFunc:                  getClientFunc,
		podResourcesFilter:             podResourcesFilter,
		resourceNameToZoneTypeMap:      resourceNameToZoneTypeMap,
		needValidationResources:        needValidationResources,
		needAggregateReportingDevices:  conf.NeedAggregateReportingDevices,
		reservedCPUs:                   reservedCPUSet,
	}

	return adapter, nil
}

func (p *topologyAdapterImpl) GetTopologyZonesAndResources(parentCtx context.Context) ([]*nodev1alpha1.TopologyZone, *nodev1alpha1.Resources, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	// always force getting pod list instead of cache
	ctx := context.WithValue(parentCtx, metaserverpod.BypassCacheKey, metaserverpod.BypassCacheTrue)

	ctx, cancel := context.WithTimeout(ctx, getTopologyZonesTimeout)
	defer cancel()
	podList, err := p.metaServer.GetPodList(ctx, nil)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get pod list from metaServer failed")
	}

	listPodResourcesResponse, err := p.client.List(ctx, &podresv1.ListPodResourcesRequest{})
	if err != nil {
		return nil, nil, errors.Wrap(err, "list pod from pod resource server failed")
	}

	allocatableResources, err := p.client.GetAllocatableResources(ctx, &podresv1.AllocatableResourcesRequest{})
	if err != nil {
		return nil, nil, errors.Wrap(err, "get allocatable Resources from pod resource server failed")
	}

	listPodResourcesResponseStr, _ := json.Marshal(listPodResourcesResponse)
	allocatableResourcesResponseStr, _ := json.Marshal(allocatableResources)
	if klog.V(5).Enabled() {
		klog.Infof("list pod Resources: %s\n allocatable Resources: %s", string(listPodResourcesResponseStr),
			string(allocatableResourcesResponseStr))
	}

	// validate pod Resources server response to make sure report topology status is correct
	if err = p.validatePodResourcesServerResponse(allocatableResources, listPodResourcesResponse); err != nil {
		return nil, nil, errors.Wrap(err, "validate pod Resources server response failed")
	}

	nodeResources, err := aggregateNodeResources(allocatableResources)
	if err != nil {
		return nil, nil, errors.Wrap(err, "aggregate node resources failed")
	}

	podResources := listPodResourcesResponse.GetPodResources()
	if len(podResources) == 0 {
		klog.Warning("list pod resources response is empty")
	}

	// filter already allocated pods
	podResourcesList := filterAllocatedPodResourcesList(podResources)

	// get numa Allocations by pod Resources
	zoneAllocations, err := p.getZoneAllocations(podList, podResourcesList)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get zone allocations failed")
	}

	// get zone resources by allocatable resources
	zoneResources, err := p.getZoneResources(allocatableResources)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get zone resources failed")
	}

	// get zone attributes by allocatable resources
	zoneAttributes, err := p.getZoneAttributes(allocatableResources)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get zone attributes failed")
	}

	// get zone siblings by SiblingNumaMap
	zoneSiblings, err := p.getZoneSiblings()
	if err != nil {
		return nil, nil, errors.Wrap(err, "get zone siblings failed")
	}

	// initialize a topology zone generator by numa socket zone node map
	topologyZoneGenerator, err := util.NewNumaSocketTopologyZoneGenerator(p.numaSocketZoneNodeMap)
	if err != nil {
		return nil, nil, err
	}

	// add other children zone node of numa or socket into topology zone generator by allocatable resources
	err = p.addNumaSocketChildrenZoneNodes(topologyZoneGenerator, allocatableResources)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get socket and numa zone topology failed")
	}

	err = p.addDeviceZoneNodes(topologyZoneGenerator, allocatableResources)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get device zone topology failed")
	}

	// add cache group zone node into topology zone generator by numaCacheGroupZoneNodeMap
	if p.agentConf.EnableReportL3CacheGroup && strings.Contains(strings.ToLower(p.metaServer.MachineInfo.CPUVendorID), string(CPUVendorAMD)) {
		err = p.addCacheGroupZoneNodes(topologyZoneGenerator)
		if err != nil {
			return nil, nil, errors.Wrap(err, "get cache group zone topology failed")
		}
	}

	return topologyZoneGenerator.GenerateTopologyZoneStatus(zoneAllocations, zoneResources, zoneAttributes, zoneSiblings, nil, nil), nodeResources, nil
}

// aggregateNodeResources builds node-level Allocatable/Capacity ResourceLists
// from AllocatableResourcesResponse.Resources aggregated quantities. When a
// resource does not report a node-level aggregated quantity (0) but does report a
// per-NUMA list, the list is summed as a fallback so the resource is not dropped.
// Devices are included by counting their device ids per resource name. Parse
// failures are surfaced as an aggregate error instead of being silently dropped.
func aggregateNodeResources(resp *podresv1.AllocatableResourcesResponse) (*nodev1alpha1.Resources, error) {
	if resp == nil {
		return &nodev1alpha1.Resources{}, nil
	}
	allocatable := v1.ResourceList{}
	capacity := v1.ResourceList{}
	var errList []error

	addQuantity := func(list v1.ResourceList, name v1.ResourceName, value float64) {
		q, err := resource.ParseQuantity(fmt.Sprintf("%.2f", value))
		if err != nil {
			errList = append(errList, fmt.Errorf("parse resource %s quantity %v failed: %v", name, value, err))
			return
		}
		if existing, ok := list[name]; ok {
			existing.Add(q)
			list[name] = existing
		} else {
			list[name] = q
		}
	}

	sumTopoList := func(list []*podresv1.TopologyAwareQuantity) float64 {
		var sum float64
		for _, tq := range list {
			if tq != nil {
				sum += tq.ResourceValue
			}
		}
		return sum
	}

	for _, r := range resp.Resources {
		if r == nil {
			continue
		}
		name := v1.ResourceName(r.ResourceName)

		allocQty := r.AggregatedAllocatableQuantity
		if allocQty == 0 && len(r.TopologyAwareAllocatableQuantityList) > 0 {
			allocQty = sumTopoList(r.TopologyAwareAllocatableQuantityList)
		}
		addQuantity(allocatable, name, allocQty)

		capQty := r.AggregatedCapacityQuantity
		if capQty == 0 && len(r.TopologyAwareCapacityQuantityList) > 0 {
			capQty = sumTopoList(r.TopologyAwareCapacityQuantityList)
		}
		addQuantity(capacity, name, capQty)
	}

	// include devices by counting their reported device ids per resource name
	for _, d := range resp.Devices {
		if d == nil {
			continue
		}
		name := v1.ResourceName(d.ResourceName)
		q := *resource.NewQuantity(int64(len(d.DeviceIds)), resource.DecimalSI)
		if existing, ok := allocatable[name]; ok {
			existing.Add(q)
			allocatable[name] = existing
		} else {
			allocatable[name] = q
		}
		if existing, ok := capacity[name]; ok {
			existing.Add(q)
			capacity[name] = existing
		} else {
			capacity[name] = q
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}
	return &nodev1alpha1.Resources{
		Allocatable: &allocatable,
		Capacity:    &capacity,
	}, nil
}

// GetTopologyPolicy return newest topology policy status
func (p *topologyAdapterImpl) GetTopologyPolicy(ctx context.Context) (nodev1alpha1.TopologyPolicy, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	klConfig, err := p.metaServer.GetKubeletConfig(ctx)
	if err != nil {
		return "", errors.Wrap(err, "get kubelet config failed")
	}

	return utils.GenerateTopologyPolicy(klConfig.TopologyManagerPolicy, klConfig.TopologyManagerScope), nil
}

func (p *topologyAdapterImpl) Run(ctx context.Context, handler func()) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	var closeChan chan struct{}
	p.client, closeChan = podresources.EndpointAutoDiscoveryPodResourcesClient(p.endpoints, p.getClientFunc)

	// register file watcher to watch qrm checkpoint file change
	watcher, err := general.RegisterFileEventWatcher(
		ctx.Done(),
		general.FileWatcherInfo{
			Path:     p.kubeletResourcePluginPaths,
			Filename: p.kubeletResourcePluginStateFile,
			Op:       fsnotify.Create,
		},
	)
	if err != nil {
		return fmt.Errorf("register file watcher failed, err: %s", err)
	}

	// wait for metrics cache sync
	if !cache.WaitForCacheSync(ctx.Done(), p.metaServer.MetricsFetcher.HasSynced) {
		return fmt.Errorf("wait for cache sync failed")
	}

	// start a goroutine to watch qrm checkpoint file change and notify to update topology status,
	// and when qrm checkpoint file changed, it means that the topology status may be changed
	go func() {
		defer func() {
			close(closeChan)
		}()
		for {
			select {
			case <-ctx.Done():
				klog.Infof("stopping pod resources server topology adapter")
				return
			case _, ok := <-watcher:
				if !ok {
					klog.Warningf("watcher channel closed")
					return
				}
				klog.Infof("qrm state file changed, notify to update topology status")
				if handler != nil {
					handler()
				}
			}
		}
	}()

	go wait.Until(p.syncMemoryBandwidth, syncMemoryBandwidthInterval, ctx.Done())

	return nil
}

// validatePodResourcesServerResponse validate pod resources server response, if the resource is empty,
// maybe the kubelet or qrm plugin is restarting
func (p *topologyAdapterImpl) validatePodResourcesServerResponse(allocatableResourcesResponse *podresv1.AllocatableResourcesResponse,
	listPodResourcesResponse *podresv1.ListPodResourcesResponse,
) error {
	if len(p.needValidationResources) > 0 {
		if allocatableResourcesResponse == nil {
			return fmt.Errorf("allocatable resources response is nil")
		}

		allocResSet := sets.NewString()
		for _, res := range allocatableResourcesResponse.Resources {
			allocResSet.Insert(res.ResourceName)
		}

		if !allocResSet.HasAll(p.needValidationResources...) {
			return fmt.Errorf("allocatable resources response doen't contain all the resources that need to be validated")
		}
	}

	if listPodResourcesResponse == nil {
		return fmt.Errorf("list pod Resources response is nil")
	}

	return nil
}

// addNumaSocketChildrenZoneNodes add the child nodes of socket or numa zone nodes to the generator, the child nodes are
// generated by generateZoneNode according to TopologyLevel, Type and Name in TopologyAwareAllocatableQuantityList
func (p *topologyAdapterImpl) addNumaSocketChildrenZoneNodes(generator *util.TopologyZoneGenerator,
	allocatableResources *podresv1.AllocatableResourcesResponse,
) error {
	if allocatableResources == nil {
		return fmt.Errorf("allocatable Resources is nil")
	}

	var errList []error
	for _, resources := range allocatableResources.Resources {
		for _, quantity := range resources.TopologyAwareAllocatableQuantityList {
			if quantity == nil || len(quantity.Type) == 0 {
				continue
			}

			zoneNode, parentZoneNode, err := p.generateZoneNode(*quantity)
			if err != nil {
				errList = append(errList, fmt.Errorf("get zone key from quantity %v failed: %v", quantity, err))
				continue
			}

			if parentZoneNode == nil {
				// skip the resource which doesn't have parent zone node
				continue
			}

			err = generator.AddNode(parentZoneNode, zoneNode)
			if err != nil {
				errList = append(errList, err)
				continue
			}
		}
	}

	if len(errList) > 0 {
		return utilerrors.NewAggregate(errList)
	}

	return nil
}

// addDeviceZoneNodes add the device nodes which are children of numa zone nodes to the generator, the device nodes are
// generated by generateZoneNode according to TopologyLevel, Type and Name in TopologyAwareAllocatableQuantityList
func (p *topologyAdapterImpl) addDeviceZoneNodes(generator *util.TopologyZoneGenerator,
	allocatableResources *podresv1.AllocatableResourcesResponse,
) error {
	if allocatableResources == nil {
		return fmt.Errorf("allocatable Resources is nil")
	}
	var errList []error
	for _, device := range allocatableResources.Devices {
		if targetZoneType, ok := p.resourceNameToZoneTypeMap[device.ResourceName]; ok {
			for _, deviceId := range device.DeviceIds {
				deviceNode := util.GenerateDeviceZoneNode(deviceId, targetZoneType)
				for _, numaNode := range device.Topology.Nodes {
					numaZoneNode := util.GenerateNumaZoneNode(int(numaNode.ID))
					err := generator.AddNode(&numaZoneNode, deviceNode)
					if err != nil {
						errList = append(errList, err)
					}
				}
			}
		}
	}

	if len(errList) > 0 {
		return utilerrors.NewAggregate(errList)
	}

	return nil
}

// addCacheGroupZoneNodes add the cache group zone nodes to the generator.
func (p *topologyAdapterImpl) addCacheGroupZoneNodes(generator *util.TopologyZoneGenerator) error {
	var errList []error
	for parent, cacheGroups := range p.numaCacheGroupZoneNodeMap {
		for _, cacheGroup := range cacheGroups {
			err := generator.AddNode(&parent, cacheGroup)
			if err != nil {
				errList = append(errList, err)
				continue
			}
		}
	}

	if len(errList) > 0 {
		return utilerrors.NewAggregate(errList)
	}

	return nil
}

// getZoneResources gets a map of zone node to zone Resources. The zone node Resources is combined by allocatable
// device and allocatable resources from pod resources server
func (p *topologyAdapterImpl) getZoneResources(allocatableResources *podresv1.AllocatableResourcesResponse) (map[util.ZoneNode]nodev1alpha1.Resources, error) {
	var (
		errList []error
		err     error
	)

	if allocatableResources == nil {
		return nil, fmt.Errorf("allocatable Resources is nil")
	}

	zoneAllocatable := make(map[util.ZoneNode]*v1.ResourceList)
	zoneCapacity := make(map[util.ZoneNode]*v1.ResourceList)

	zoneAllocatable, err = p.addContainerDevices(zoneAllocatable, allocatableResources.Devices)
	if err != nil {
		return nil, err
	}

	// todo: the capacity and allocatable are equally now because the response includes all
	// 		devices which don't consider them whether is healthy
	zoneCapacity, err = p.addContainerDevices(zoneCapacity, allocatableResources.Devices)
	if err != nil {
		return nil, err
	}

	if len(p.needAggregateReportingDevices) > 0 {
		zoneAllocatable, err = p.aggregateReportDevicesToSocket(zoneAllocatable)
		if err != nil {
			return nil, err
		}

		zoneCapacity, err = p.aggregateReportDevicesToSocket(zoneCapacity)
		if err != nil {
			return nil, err
		}
	}

	// calculate Resources capacity and allocatable
	for _, resources := range allocatableResources.Resources {
		if resources == nil {
			continue
		}

		resourceName := v1.ResourceName(resources.ResourceName)
		zoneCapacity, err = p.addTopologyAwareQuantity(zoneCapacity, resourceName, resources.TopologyAwareCapacityQuantityList)
		if err != nil {
			errList = append(errList, err)
			continue
		}

		zoneAllocatable, err = p.addTopologyAwareQuantity(zoneAllocatable, resourceName, resources.TopologyAwareAllocatableQuantityList)
		if err != nil {
			errList = append(errList, err)
			continue
		}
	}

	zoneAllocatable, zoneCapacity, err = p.addNumaMemoryBandwidth(zoneAllocatable, zoneCapacity)
	if err != nil {
		errList = append(errList, err)
	}

	if p.agentConf.EnableReportL3CacheGroup && strings.Contains(strings.ToLower(p.metaServer.MachineInfo.CPUVendorID), string(CPUVendorAMD)) {
		// process cache group zone node resources
		for cacheID, cpusets := range p.cacheGroupCPUsMap {
			cacheGroupZone := util.GenerateCacheGroupZoneNode(cacheID)
			// calculate capacity by the sum of cache group cpus
			capacity, err := resource.ParseQuantity(fmt.Sprintf("%d", cpusets.Len()))
			if err != nil {
				errList = append(errList, err)
			}
			// calculate the allocatable amount by deducting the reserved cpus
			cacheGroupCPUSets := machine.NewCPUSet(cpusets.List()...)
			allocatableCPUSets := cacheGroupCPUSets.Difference(p.reservedCPUs)
			allocatable, err := resource.ParseQuantity(fmt.Sprintf("%d", allocatableCPUSets.Size()))
			if err != nil {
				errList = append(errList, err)
			}

			zoneAllocatable[cacheGroupZone] = &v1.ResourceList{
				"cpu": allocatable,
			}
			zoneCapacity[cacheGroupZone] = &v1.ResourceList{
				"cpu": capacity,
			}
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	resources := make(map[util.ZoneNode]nodev1alpha1.Resources)
	for zone, capacity := range zoneCapacity {
		allocatable, ok := zoneAllocatable[zone]
		if !ok {
			return nil, fmt.Errorf("zone %v capacity found but allocatable is not found", zone)
		}

		resources[zone] = nodev1alpha1.Resources{
			Capacity:    capacity,
			Allocatable: allocatable,
		}
	}

	return resources, nil
}

// getZoneAllocations gets a map of zone nodes to zone allocations computed from a list of pod resources that aggregates per-container allocations using
// aggregateContainerAllocated. The podResourcesFilter is used to filter out some pods that do not need to be reported to cnr
func (p *topologyAdapterImpl) getZoneAllocations(podList []*v1.Pod, podResourcesList []*podresv1.PodResources) (map[util.ZoneNode]util.ZoneAllocations, error) {
	var (
		err     error
		errList []error
	)

	podMap := native.GetPodKeyMap(podList, native.GenerateUniqObjectNameKey)
	zoneAllocationsMap := make(map[util.ZoneNode]util.ZoneAllocations)
	for _, podResources := range podResourcesList {
		if podResources == nil {
			continue
		}

		podKey := native.GenerateNamespaceNameKey(podResources.Namespace, podResources.Name)
		pod, ok := podMap[podKey]
		if !ok {
			errList = append(errList, fmt.Errorf("pod %s not found in metaserver", podKey))
			continue
		}

		if native.PodIsTerminated(pod) {
			continue
		}

		// the pod resource filter will filter out unwanted pods
		if p.podResourcesFilter != nil {
			podResources, err = p.podResourcesFilter(pod, podResources)
			if err != nil {
				errList = append(errList, err)
				continue
			}

			// if podResources is nil, it means that the pod is filtered out
			if podResources == nil {
				continue
			}
		}

		// aggregates resources in each zone used by all containers of the pod
		podAllocated, err := p.aggregateContainerAllocated(pod.ObjectMeta, podResources.Containers)
		if err != nil {
			errList = append(errList, fmt.Errorf("pod %s aggregate container allocated failed, %s", podKey, err))
			continue
		}

		// revise pod allocated according qos level
		err = p.revisePodAllocated(pod, podAllocated)
		if err != nil {
			errList = append(errList, fmt.Errorf("pod %s revise pod allocated failed, %s", podKey, err))
			continue
		}

		for zoneNode, resourceList := range podAllocated {
			_, ok := zoneAllocationsMap[zoneNode]
			if !ok {
				zoneAllocationsMap[zoneNode] = util.ZoneAllocations{}
			}

			zoneAllocationsMap[zoneNode] = append(zoneAllocationsMap[zoneNode], &nodev1alpha1.Allocation{
				Consumer: native.GenerateUniqObjectUIDKey(pod),
				Requests: resourceList,
			})
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return zoneAllocationsMap, nil
}

// revisePodAllocated is to revise pod allocated according to its qos level
func (p *topologyAdapterImpl) revisePodAllocated(pod *v1.Pod, podAllocated map[util.ZoneNode]*v1.ResourceList) error {
	qosLevel, err := p.qosConf.GetQoSLevel(pod, map[string]string{})
	if err != nil {
		return err
	}

	switch qosLevel {
	case apiconsts.PodAnnotationQoSLevelSharedCores:
		// revise shared_cores pod allocated according to its numa binding
		return p.reviseSharedCoresPodAllocated(pod, podAllocated)
	default:
		return nil
	}
}

// reviseSharedCoresPodAllocated is to revise shared_cores pod allocated according to its numa binding
func (p *topologyAdapterImpl) reviseSharedCoresPodAllocated(pod *v1.Pod, podAllocated map[util.ZoneNode]*v1.ResourceList) error {
	ok, err := util.ValidateSharedCoresWithNumaBindingPod(p.qosConf, pod, podAllocated)
	if !ok || err != nil {
		return err
	}

	for zoneNode, resourceList := range podAllocated {
		if zoneNode.Meta.Type != nodev1alpha1.TopologyTypeNuma {
			continue
		}

		if resourceList != nil &&
			(!resourceList.Cpu().IsZero() || !resourceList.Memory().IsZero()) {

			// revise the allocated resources to the binding numa node
			requests, _ := resourceutil.PodRequestsAndLimits(pod)
			if requests != nil {
				(*resourceList)[v1.ResourceCPU] = requests.Cpu().DeepCopy()
				(*resourceList)[v1.ResourceMemory] = requests.Memory().DeepCopy()
			}

			// shared_cores with numa binding pod cpu and memory are only bound to one numa,
			break
		}
	}

	return nil
}

// getZoneAttributes gets a map of zone node to zone attributes, which is generated from the annotation of
// topology aware quantity and socket and numa zone are not support attribute here
func (p *topologyAdapterImpl) getZoneAttributes(allocatableResources *podresv1.AllocatableResourcesResponse) (map[util.ZoneNode]util.ZoneAttributes, error) {
	if allocatableResources == nil {
		return nil, fmt.Errorf("allocatable Resources is nil")
	}

	var errList []error
	zoneAttributes := make(map[util.ZoneNode]util.ZoneAttributes)
	for _, resources := range allocatableResources.Resources {
		if resources == nil {
			continue
		}

		for _, quantity := range resources.TopologyAwareAllocatableQuantityList {
			// only quantity with type need report attributes, and others such as Socket and Numa
			// no need report that
			if quantity == nil || len(quantity.Type) == 0 {
				continue
			}

			zoneNode, _, err := p.generateZoneNode(*quantity)
			if err != nil {
				errList = append(errList, fmt.Errorf("get zone node from quantity %v failed: %v", quantity, err))
				continue
			}

			if _, ok := zoneAttributes[zoneNode]; !ok {
				zoneAttributes[zoneNode] = util.ZoneAttributes{}
			}

			var attrs []nodev1alpha1.Attribute
			for annoKey, value := range quantity.Annotations {
				attrs = append(attrs, nodev1alpha1.Attribute{
					Name:  annoKey,
					Value: value,
				})
			}

			zoneAttributes[zoneNode] = util.MergeAttributes(zoneAttributes[zoneNode], attrs)
		}
	}

	// generate the attributes of numa zone node
	for numaNode := range p.numaSocketZoneNodeMap {
		zoneAttributes[numaNode] = util.MergeAttributes(zoneAttributes[numaNode], p.generateNumaNodeAttr(numaNode))
	}

	// generate the attributes of cache group zone node.
	if p.agentConf.EnableReportL3CacheGroup && strings.Contains(strings.ToLower(p.metaServer.MachineInfo.CPUVendorID), string(CPUVendorAMD)) {
		for groupID, cpus := range p.cacheGroupCPUsMap {
			cacheGroupZoneNode := util.GenerateCacheGroupZoneNode(groupID)

			zoneAttributes[cacheGroupZoneNode] = util.ZoneAttributes{
				nodev1alpha1.Attribute{
					Name:  consts.ZoneAttributeNameCPULists,
					Value: machine.NewCPUSet(cpus.List()...).String(),
				},
			}
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return zoneAttributes, nil
}

func (p *topologyAdapterImpl) generateNumaNodeAttr(node util.ZoneNode) []nodev1alpha1.Attribute {
	var attrs []nodev1alpha1.Attribute

	attrs = append(attrs, p.generateNodeDistanceAttr(node)...)
	if p.agentConf.EnableReportThreadTopology {
		attrs = append(attrs, p.generateNumaNodeThreadTopologyAttr(node)...)
	}
	attrs = append(attrs, p.generateNumaNodeResourceReservedAttr(node)...)

	return attrs
}

func (p *topologyAdapterImpl) generateNumaNodeThreadTopologyAttr(node util.ZoneNode) []nodev1alpha1.Attribute {
	var attrs []nodev1alpha1.Attribute

	numaID, err := strconv.Atoi(node.Meta.Name)
	if err != nil {
		klog.Warningf("convert numaID to int failed: %v", err)
		return attrs
	}
	numaCPUSets := p.metaServer.KatalystMachineInfo.NUMAToCPUs[numaID]

	var threadTopology string
	for _, cpuID := range numaCPUSets.ToSliceInt() {
		threadTopology += fmt.Sprintf("%d:%d,", cpuID, p.threadSiblingMap[cpuID])
	}
	threadTopology = strings.TrimSuffix(threadTopology, ",")

	attrs = append(attrs, nodev1alpha1.Attribute{
		Name:  consts.ZoneAttributeNameThreadTopologyInfo,
		Value: threadTopology,
	})

	return attrs
}

func (p *topologyAdapterImpl) generateNumaNodeResourceReservedAttr(node util.ZoneNode) []nodev1alpha1.Attribute {
	var attrs []nodev1alpha1.Attribute

	numaID, err := strconv.Atoi(node.Meta.Name)
	if err != nil {
		klog.Warningf("convert numaID to int failed: %v", err)
		return attrs
	}

	numaCapacity := p.metaServer.KatalystMachineInfo.NUMAToCPUs[numaID]
	numaReserved := numaCapacity.Intersection(p.reservedCPUs)
	if numaReserved.IsEmpty() {
		return attrs
	}

	attrs = append(attrs, nodev1alpha1.Attribute{
		Name:  consts.ZoneAttributeNameReservedCPUList,
		Value: numaReserved.String(),
	})

	return attrs
}

func (p *topologyAdapterImpl) generateNodeDistanceAttr(node util.ZoneNode) []nodev1alpha1.Attribute {
	var (
		distances []int
		attrs     []nodev1alpha1.Attribute
	)

	numaID, err := strconv.Atoi(node.Meta.Name)
	if err != nil {
		klog.Warningf("convert numaID to int failed: %v", err)
		return attrs
	}

	distanceInfos := p.numaDistanceMap[numaID]
	for _, distanceInfo := range distanceInfos {
		distances = append(distances, distanceInfo.Distance)
	}

	attrs = append(attrs, nodev1alpha1.Attribute{
		Name:  consts.ZoneAttributeNameNUMADistance,
		Value: general.IntSliceToString(distances),
	})

	return attrs
}

// aggregateContainerAllocated aggregates resources in each zone used by all containers of a pod and returns a map of zone node to
// container allocated resources.
func (p *topologyAdapterImpl) aggregateContainerAllocated(podMeta metav1.ObjectMeta, containers []*podresv1.ContainerResources) (map[util.ZoneNode]*v1.ResourceList, error) {
	var errList []error

	podAllocated := make(map[util.ZoneNode]*v1.ResourceList)
	for _, containerResources := range containers {
		if containerResources == nil {
			continue
		}

		var err error
		containerAllocated := make(map[util.ZoneNode]*v1.ResourceList)
		containerAllocated, err = p.addContainerDevices(containerAllocated, containerResources.Devices)
		if err != nil {
			errList = append(errList, fmt.Errorf("get container %s devices allocated failed: %s",
				containerResources.Name, err))
			continue
		}

		containerAllocated, err = p.addContainerResources(containerAllocated, containerResources.Resources)
		if err != nil {
			errList = append(errList, fmt.Errorf("get container %s resources allocated failed: %s",
				containerResources.Name, err))
			continue
		}

		// add container memory bandwidth according to its allocated numa resources
		containerAllocated, err = p.addContainerMemoryBandwidth(containerAllocated, podMeta, containerResources.Name)
		if err != nil {
			errList = append(errList, fmt.Errorf("get container %s memory bandwidth failed: %s",
				containerResources.Name, err))
			continue
		}

		for zoneNode, resourceList := range containerAllocated {
			if resourceList == nil {
				continue
			}

			for resourceName, quantity := range *resourceList {
				podAllocated = addZoneQuantity(podAllocated, zoneNode, resourceName, quantity)
			}
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return podAllocated, nil
}

// addContainerDevices add all numa zone device into the zone resources map, and the skipDeviceNames is used
// to filter out some devices that do not need to be reported to cnr. The device name is the resource name and
// the quantity is the number of devices.
func (p *topologyAdapterImpl) addContainerDevices(zoneResources map[util.ZoneNode]*v1.ResourceList,
	containerDevices []*podresv1.ContainerDevices,
) (map[util.ZoneNode]*v1.ResourceList, error) {
	var errList []error

	if zoneResources == nil {
		zoneResources = make(map[util.ZoneNode]*v1.ResourceList)
	}

	for _, device := range containerDevices {
		if device == nil || device.Topology == nil {
			continue
		}
		if p.skipDeviceNames != nil && p.skipDeviceNames.Has(device.ResourceName) {
			continue
		}
		resourceName := v1.ResourceName(device.ResourceName)
		for _, node := range device.Topology.Nodes {
			if node == nil {
				continue
			}
			zoneNode := util.GenerateNumaZoneNode(int(node.ID))
			zoneResources = addZoneQuantity(zoneResources, zoneNode, resourceName, oneQuantity)

			if zoneType, ok := p.resourceNameToZoneTypeMap[device.ResourceName]; ok {
				for _, deviceId := range device.DeviceIds {
					deviceNode := util.GenerateDeviceZoneNode(deviceId, zoneType)
					zoneResources = addZoneQuantity(zoneResources, deviceNode, resourceName, oneQuantity)
				}
			}
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return zoneResources, nil
}

func (p *topologyAdapterImpl) aggregateReportDevicesToSocket(zoneResources map[util.ZoneNode]*v1.ResourceList) (map[util.ZoneNode]*v1.ResourceList, error) {
	if zoneResources == nil {
		zoneResources = make(map[util.ZoneNode]*v1.ResourceList)
	}
	deviceSocketLevelQuantity := make(map[string]map[int]*resource.Quantity)

	for zoneNode, resourceList := range zoneResources {
		if resourceList == nil || zoneNode.Meta.Type != nodev1alpha1.TopologyTypeNuma {
			continue
		}

		nodeID, err := strconv.Atoi(zoneNode.Meta.Name)
		if err != nil {
			klog.Warningf("failed to convert numa %s to int: %v", zoneNode.Meta.Name, err)
			continue
		}

		socketID, ok := p.metaServer.NUMANodeIDToSocketID[nodeID]
		if !ok {
			klog.Warningf("failed to get socketID for numa %d", nodeID)
			continue
		}

		for resourceName, quantity := range *resourceList {
			if _, ok := deviceSocketLevelQuantity[string(resourceName)]; !ok {
				deviceSocketLevelQuantity[string(resourceName)] = make(map[int]*resource.Quantity)
			}
			if _, ok := deviceSocketLevelQuantity[string(resourceName)][socketID]; !ok {
				deviceSocketLevelQuantity[string(resourceName)][socketID] = &resource.Quantity{}
			}
			deviceSocketLevelQuantity[string(resourceName)][socketID].Add(quantity)
		}
	}

	for _, resourceName := range p.needAggregateReportingDevices {
		socketQuantity, ok := deviceSocketLevelQuantity[resourceName]
		if !ok {
			continue
		}
		for socketID, quantity := range socketQuantity {
			zoneNode := util.GenerateSocketZoneNode(socketID)
			zoneResources = addZoneQuantity(zoneResources, zoneNode, v1.ResourceName(resourceName), *quantity)
		}
	}

	return zoneResources, nil
}

// addContainerResources add all container resources into the zone resources map, get each resource of each zone node
// and add them together to get the total resource of each zone node.
func (p *topologyAdapterImpl) addContainerResources(zoneResources map[util.ZoneNode]*v1.ResourceList,
	topoAwareResources []*podresv1.TopologyAwareResource,
) (map[util.ZoneNode]*v1.ResourceList, error) {
	var (
		errList []error
		err     error
	)

	if zoneResources == nil {
		zoneResources = make(map[util.ZoneNode]*v1.ResourceList)
	}

	for _, resources := range topoAwareResources {
		if resources == nil {
			continue
		}

		resourceName := v1.ResourceName(resources.ResourceName)
		zoneResources, err = p.addTopologyAwareQuantity(zoneResources, resourceName, resources.OriginalTopologyAwareQuantityList)
		if err != nil {
			errList = append(errList, err)
			continue
		}
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return zoneResources, nil
}

// addTopologyAwareQuantity add zone node resource into the map according to TopologyAwareQuantity list. Each TopologyAwareQuantity has a
// list of topology nodes, and each topology node has name, type, topology level, and annotations, and the resource value. The zone node
// is determined by the topology node name, type, topology level,
func (p *topologyAdapterImpl) addTopologyAwareQuantity(zoneResourceList map[util.ZoneNode]*v1.ResourceList, resourceName v1.ResourceName,
	topoAwareQuantityList []*podresv1.TopologyAwareQuantity,
) (map[util.ZoneNode]*v1.ResourceList, error) {
	var errList []error

	if zoneResourceList == nil {
		zoneResourceList = make(map[util.ZoneNode]*v1.ResourceList)
	}

	for _, quantity := range topoAwareQuantityList {

		if quantity == nil {
			continue
		}

		zoneNode, _, err := p.generateZoneNode(*quantity)
		if err != nil {
			errList = append(errList, fmt.Errorf("get zone node from quantity %v failed: %v", quantity, err))
			continue
		}

		resourceValue, err := resource.ParseQuantity(fmt.Sprintf("%.2f", quantity.ResourceValue))
		if err != nil {
			errList = append(errList, fmt.Errorf("parse resource: %s for zone %s failed: %s", resourceName, zoneNode, err))
			continue
		}

		zoneResourceList = addZoneQuantity(zoneResourceList, zoneNode, resourceName, resourceValue)
	}

	if len(errList) > 0 {
		return nil, utilerrors.NewAggregate(errList)
	}

	return zoneResourceList, nil
}

// addZoneQuantity add a zone and resource quantity into the zone resource map, if the zone node is not in the map,
// then create a new resource list for the zone node, and add the resource quantity into the resource list. If the
// zone node is in the map, then get the resource list from the map, and add the resource quantity into the resource
// list.
func addZoneQuantity(zoneResourceList map[util.ZoneNode]*v1.ResourceList, zoneNode util.ZoneNode,
	resourceName v1.ResourceName, value resource.Quantity,
) map[util.ZoneNode]*v1.ResourceList {
	if zoneResourceList == nil {
		zoneResourceList = make(map[util.ZoneNode]*v1.ResourceList)
	}

	resourceListPtr, ok := zoneResourceList[zoneNode]
	if !ok || resourceListPtr == nil {
		resourceListPtr = &v1.ResourceList{}
		zoneResourceList[zoneNode] = resourceListPtr
	}
	resourceList := *resourceListPtr

	quantity, resourceOk := resourceList[resourceName]
	if !resourceOk {
		quantity = resource.Quantity{}
		resourceList[resourceName] = quantity
	}

	quantity.Add(value)
	if strings.HasPrefix(string(resourceName), v1.ResourceHugePagesPrefix) {
		quantity.Format = resource.BinarySI
	}
	resourceList[resourceName] = quantity

	return zoneResourceList
}

// generateZoneNode get zone node and its parent zone node from quantity according to quantity type and topology level
//   - if Type is empty, it means that the zone is socket or numa according to TopologyLevel
//   - if Type is not empty, it means that the zone is a child of socket or a child of numa determined by TopologyLevel,
//     and the zone name is determined by the quantity name or its resource identifier if existed.
func (p *topologyAdapterImpl) generateZoneNode(quantity podresv1.TopologyAwareQuantity) (util.ZoneNode, *util.ZoneNode, error) {
	nodeID := int(quantity.Node)
	if len(quantity.Type) == 0 {
		switch quantity.TopologyLevel {
		case podresv1.TopologyLevel_NUMA:
			zoneNode := util.GenerateNumaZoneNode(nodeID)
			parentZoneNode, ok := p.numaSocketZoneNodeMap[zoneNode]
			if !ok {
				return util.ZoneNode{}, nil, fmt.Errorf("numa zone node %v parent not found", zoneNode)
			}
			return zoneNode, &parentZoneNode, nil
		case podresv1.TopologyLevel_SOCKET:
			zoneNode := util.GenerateSocketZoneNode(nodeID)
			return zoneNode, nil, nil
		default:
			return util.ZoneNode{}, nil, fmt.Errorf("quantity %v unsupport topology level: %s", quantity, quantity.TopologyLevel)
		}
	} else {
		// if quantity has type, the zone's type is quantity type and name is quantity name by default,
		// and if it has resource identifier annotation use it instead
		zoneName := quantity.Name
		if identifier, ok := quantity.Annotations[apiconsts.ResourceAnnotationKeyResourceIdentifier]; ok && len(identifier) != 0 {
			zoneName = identifier
		}

		zoneNode := util.ZoneNode{
			Meta: util.ZoneMeta{
				Type: nodev1alpha1.TopologyType(quantity.Type),
				Name: zoneName,
			},
		}

		if identifier, ok := quantity.Annotations[apiconsts.ResourceAnnotationKeyResourceIdentifier]; ok && len(identifier) == 0 {
			// if quantity has resource identifier annotation, but it is empty, it means it is unique and the parent zone node
			// already exists, we can just return the zone node and nil parent zone node
			return zoneNode, nil, nil
		}

		switch quantity.TopologyLevel {
		case podresv1.TopologyLevel_NUMA:
			parentZoneNode := util.GenerateNumaZoneNode(nodeID)
			return zoneNode, &parentZoneNode, nil
		case podresv1.TopologyLevel_SOCKET:
			parentZoneNode := util.GenerateSocketZoneNode(nodeID)
			return zoneNode, &parentZoneNode, nil
		default:
			// if quantity topology level is not numa or socket, it means that the zone is a child of socket or numa,
			// and the zone node is determined by the quantity name or its resource identifier if existed.
			return zoneNode, nil, nil
		}
	}
}

func (p *topologyAdapterImpl) getZoneSiblings() (map[util.ZoneNode]util.ZoneSiblings, error) {
	zoneSiblings := make(map[util.ZoneNode]util.ZoneSiblings)
	for id, siblings := range p.metaServer.SiblingNumaMap {
		zoneNode := util.GenerateNumaZoneNode(id)
		zoneSiblings[zoneNode] = make(util.ZoneSiblings, 0)
		for sibling := range siblings {
			zoneSiblings[zoneNode] = append(zoneSiblings[zoneNode], nodev1alpha1.Sibling{
				Type: nodev1alpha1.TopologyTypeNuma,
				Name: strconv.Itoa(sibling),
			})
		}
	}

	return zoneSiblings, nil
}

// addContainerMemoryBandwidth add container memory bandwidth according to numa cpu allocated and cpu request
func (p *topologyAdapterImpl) addContainerMemoryBandwidth(zoneAllocated map[util.ZoneNode]*v1.ResourceList, podMeta metav1.ObjectMeta, name string) (map[util.ZoneNode]*v1.ResourceList, error) {
	spec, err := p.metaServer.GetContainerSpec(string(podMeta.UID), name)
	if err != nil {
		return nil, err
	}

	cpuRequest := native.CPUQuantityGetter()(spec.Resources.Requests)
	if cpuRequest.IsZero() {
		return zoneAllocated, nil
	}

	numaAllocated := make(map[util.ZoneNode]*v1.ResourceList)
	for zoneNode, allocated := range zoneAllocated {
		// only consider numa which is allocated cpu and memory bandwidth capacity greater than zero
		if zoneNode.Meta.Type == nodev1alpha1.TopologyTypeNuma && allocated != nil &&
			(*allocated).Cpu().CmpInt64(0) > 0 {
			numaAllocated[zoneNode] = allocated
		}
	}

	// only numa allocated container need consider memory bandwidth
	if len(numaAllocated) > 0 {
		memoryBandwidthRequest, err := spd.GetContainerMemoryBandwidthRequest(p.metaServer, podMeta, int(cpuRequest.Value()))
		if err != nil {
			return nil, err
		}

		if memoryBandwidthRequest > 0 {
			memoryBandwidthRequestPerNuma := memoryBandwidthRequest / len(numaAllocated)
			for _, allocated := range numaAllocated {
				(*allocated)[apiconsts.ResourceMemoryBandwidth] = *resource.NewQuantity(int64(memoryBandwidthRequestPerNuma), resource.BinarySI)
			}
		}
	}

	return zoneAllocated, nil
}

// addNumaMemoryBandwidthResources add numa memory bandwidth by numa to memory bandwidth map
func (p *topologyAdapterImpl) addNumaMemoryBandwidthResources(zoneResources map[util.ZoneNode]*v1.ResourceList, memoryBandwidthMap map[int]int64) (map[util.ZoneNode]*v1.ResourceList, error) {
	for id, memoryBandwidth := range memoryBandwidthMap {
		if memoryBandwidth <= 0 {
			continue
		}

		numaZoneNode := util.GenerateNumaZoneNode(id)
		res, ok := zoneResources[numaZoneNode]
		if !ok || res == nil {
			zoneResources[numaZoneNode] = &v1.ResourceList{}
		}
		(*zoneResources[numaZoneNode])[apiconsts.ResourceMemoryBandwidth] = *resource.NewQuantity(memoryBandwidth, resource.BinarySI)
	}
	return zoneResources, nil
}

func (p *topologyAdapterImpl) addNumaMemoryBandwidth(
	zoneAllocatable,
	zoneCapacity map[util.ZoneNode]*v1.ResourceList,
) (map[util.ZoneNode]*v1.ResourceList, map[util.ZoneNode]*v1.ResourceList, error) {
	if p.numaMBWCapacityMap == nil || p.numaMBWAllocatableMap == nil {
		return nil, nil, fmt.Errorf("numaMBWCapacityMap or numaMBWAllocatableMap is nil")
	}

	var err error
	zoneCapacity, err = p.addNumaMemoryBandwidthResources(zoneCapacity, p.numaMBWCapacityMap)
	if err != nil {
		return nil, nil, fmt.Errorf("add numa memory bandwidth capacity error: %v", err)
	}
	zoneAllocatable, err = p.addNumaMemoryBandwidthResources(zoneAllocatable, p.numaMBWAllocatableMap)
	if err != nil {
		return nil, nil, fmt.Errorf("add numa memory bandwidth allocatable error: %v", err)
	}
	return zoneAllocatable, zoneCapacity, nil
}

func (p *topologyAdapterImpl) syncMemoryBandwidth() {
	numaMBWCapacityMap := helper.GetNumaAvgMBWCapacityMap(p.metaServer.MetricsFetcher, p.metaServer.SiblingNumaAvgMBWCapacityMap)
	numaMBWAllocatableMap := helper.GetNumaAvgMBWAllocatableMap(p.metaServer.MetricsFetcher, p.metaServer.SiblingNumaInfo, numaMBWCapacityMap)

	p.mutex.Lock()
	defer p.mutex.Unlock()

	if !reflect.DeepEqual(p.numaMBWCapacityMap, numaMBWCapacityMap) {
		general.Infof("numa memory bandwidth capacity map updated from %v to %v", p.numaMBWCapacityMap, numaMBWCapacityMap)
		p.numaMBWCapacityMap = numaMBWCapacityMap
	}

	if !reflect.DeepEqual(p.numaMBWAllocatableMap, numaMBWAllocatableMap) {
		general.Infof("numa memory bandwidth allocatable map updated from %v to %v", p.numaMBWAllocatableMap, numaMBWAllocatableMap)
		p.numaMBWAllocatableMap = numaMBWAllocatableMap
	}
}

// filterAllocatedPodResourcesList is to filter pods that have allocated devices or Resources
func filterAllocatedPodResourcesList(podResourcesList []*podresv1.PodResources) []*podresv1.PodResources {
	allocatedPodResourcesList := make([]*podresv1.PodResources, 0, len(podResourcesList))
	isAllocatedPod := func(pod *podresv1.PodResources) bool {
		if pod == nil {
			return false
		}

		// filter allocated pod by whether it has at least one container with
		// devices or Resources
		for _, container := range pod.Containers {
			if container != nil && (len(container.Devices) != 0 ||
				len(container.Resources) != 0) {
				return true
			}
		}

		return false
	}

	for _, pod := range podResourcesList {
		if isAllocatedPod(pod) {
			allocatedPodResourcesList = append(allocatedPodResourcesList, pod)
		}
	}

	return allocatedPodResourcesList
}
