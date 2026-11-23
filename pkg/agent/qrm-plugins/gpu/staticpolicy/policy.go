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

package staticpolicy

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"

	"github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-api/pkg/plugins/skeleton"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	appqrm "github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/baseplugin"
	gpuconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/customdeviceplugin"
	devicepluginregistry "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/customdeviceplugin/registry"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/resourceplugin"
	resourcepluginregistry "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/resourceplugin/registry"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/state"
	gpuutil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/gpu/util"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/periodicalhandler"
	"github.com/kubewharf/katalyst-core/pkg/config"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

// StaticPolicy is the static gpu policy
type StaticPolicy struct {
	sync.RWMutex
	pluginapi.UnimplementedResourcePluginServer
	*baseplugin.BasePlugin

	name    string
	stopCh  chan struct{}
	started bool

	emitter metrics.MetricEmitter

	residualHitMap map[string]int64

	associatedDeviceNames sets.String
	resourcePlugins       map[string]resourceplugin.ResourcePlugin
	customDevicePlugins   map[string]customdeviceplugin.CustomDevicePlugin
}

// NewStaticPolicy returns a static gpu policy
func NewStaticPolicy(
	agentCtx *agent.GenericContext, conf *config.Configuration,
	_ interface{}, agentName string,
) (bool, agent.Component, error) {
	wrappedEmitter := agentCtx.EmitterPool.GetDefaultMetricsEmitter().WithTags(agentName, metrics.MetricTag{
		Key: util.QRMPluginPolicyTagName,
		Val: gpuconsts.GPUResourcePluginPolicyNameStatic,
	})

	basePlugin, err := baseplugin.NewBasePlugin(agentCtx, conf, wrappedEmitter)
	if err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("failed to create base plugin: %w", err)
	}

	policyImplement := &StaticPolicy{
		emitter:               wrappedEmitter,
		stopCh:                make(chan struct{}),
		name:                  fmt.Sprintf("%s_%s", agentName, gpuconsts.GPUResourcePluginPolicyNameStatic),
		residualHitMap:        make(map[string]int64),
		BasePlugin:            basePlugin,
		resourcePlugins:       make(map[string]resourceplugin.ResourcePlugin),
		associatedDeviceNames: sets.NewString(),
		customDevicePlugins:   make(map[string]customdeviceplugin.CustomDevicePlugin),
	}

	if err = policyImplement.registerDefaultResourcePlugins(); err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("failed to register resource plugins: %w", err)
	}
	if err = policyImplement.registerDefaultCustomDevicePlugins(); err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("failed to register custom device plugins: %w", err)
	}

	pluginWrapper, err := skeleton.NewRegistrationPluginWrapper(policyImplement, conf.QRMPluginSocketDirs,
		func(key string, value int64) {
			_ = wrappedEmitter.StoreInt64(key, value, metrics.MetricTypeNameRaw)
		})
	if err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("static policy new plugin wrapper failed with error: %v", err)
	}

	return true, &agent.PluginWrapper{GenericPlugin: pluginWrapper}, nil
}

var _ skeleton.QRMPlugin = (*StaticPolicy)(nil)

// Start starts this plugin
func (p *StaticPolicy) Start() (err error) {
	general.Infof("called")

	p.Lock()
	defer func() {
		if !p.started {
			if err == nil {
				p.started = true
			} else {
				close(p.stopCh)
			}
		}
		p.Unlock()
	}()

	if p.started {
		general.Infof("already started")
		return nil
	}

	p.stopCh = make(chan struct{})

	go wait.Until(func() {
		_ = p.emitter.StoreInt64(util.MetricNameHeartBeat, 1, metrics.MetricTypeNameRaw)
	}, time.Second*30, p.stopCh)

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(gpuconsts.ClearResidualState, general.HealthzCheckStateNotReady,
		appqrm.QRMGPUPluginPeriodicalHandlerGroupName, p.clearResidualState, gpuconsts.StateCheckPeriod, gpuconsts.StateCheckTolerationTimes)
	if err != nil {
		general.Errorf("start %v failed, err: %v", gpuconsts.ClearResidualState, err)
	}

	go wait.Until(func() {
		periodicalhandler.ReadyToStartHandlersByGroup(appqrm.QRMGPUPluginPeriodicalHandlerGroupName)
	}, 5*time.Second, p.stopCh)

	p.BasePlugin.Run(p.stopCh)

	return nil
}

// Stop stops this plugin
func (p *StaticPolicy) Stop() error {
	p.Lock()
	defer func() {
		p.started = false
		p.Unlock()
		general.Infof("stopped")
	}()

	if !p.started {
		general.Warningf("already stopped")
		return nil
	}

	close(p.stopCh)

	return nil
}

// Name returns the name of this plugin
func (p *StaticPolicy) Name() string {
	return p.name
}

// ResourceName returns resource names managed by this plugin
func (p *StaticPolicy) ResourceName() string {
	return string(consts.ResourceGPUMemory)
}

func (p *StaticPolicy) ensureState(resourceName string) error {
	p.Lock()
	defer p.Unlock()

	if p.GetState() == nil {
		if err := p.InitState(); err != nil {
			return fmt.Errorf("init state failed: %v", err)
		}
	}

	if resourceName == "" {
		return nil
	}

	resourceName = gpuutil.ResolveResourceName(p.GetDeviceNameToTypeMap(), resourceName, true)
	// Check if resource exists in state
	machineState := p.GetState().GetMachineState()
	if _, ok := machineState[v1.ResourceName(resourceName)]; !ok {
		// Initialize state for this resource
		generator, ok := p.DefaultResourceStateGeneratorRegistry.GetGenerator(resourceName)
		if !ok {
			return fmt.Errorf("no state generator found for resource %s", resourceName)
		}

		allocMap, err := generator.GenerateDefaultResourceState()
		if err != nil {
			return fmt.Errorf("generate default state for %s failed: %v", resourceName, err)
		}

		p.GetState().SetResourceState(v1.ResourceName(resourceName), allocMap, false)
		general.Infof("initialized state for resource %s", resourceName)
	}

	return nil
}

// GetTopologyHints returns hints of corresponding resources
func (p *StaticPolicy) GetTopologyHints(
	ctx context.Context,
	req *pluginapi.ResourceRequest,
) (resp *pluginapi.ResourceHintsResponse, err error) {
	general.InfofV(4, "called")
	if req == nil {
		return nil, fmt.Errorf("GetTopologyHints got nil req")
	}

	if err := p.ensureState(req.ResourceName); err != nil {
		return nil, fmt.Errorf("ensure state failed: %v", err)
	}

	p.RLock()
	defer p.RUnlock()

	resourcePlugin := p.getResourcePlugin(req.ResourceName)
	if resourcePlugin == nil {
		return nil, fmt.Errorf("failed to find resource plugin by name %s", req.ResourceName)
	}
	return resourcePlugin.GetTopologyHints(ctx, req)
}

// GetPodTopologyHints returns hints of corresponding resources
func (p *StaticPolicy) GetPodTopologyHints(
	_ context.Context,
	req *pluginapi.PodResourceRequest,
) (resp *pluginapi.PodResourceHintsResponse, err error) {
	return nil, util.ErrNotImplemented
}

func (p *StaticPolicy) RemovePod(
	ctx context.Context,
	req *pluginapi.RemovePodRequest,
) (*pluginapi.RemovePodResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("RemovePod got nil req")
	}

	// It's possible that ensureState fails because there is no topology information yet.
	// We just log the error and return an empty response to avoid spamming errors,
	// because if state is not initialized, there are no pods to remove anyway.
	if err := p.ensureState(""); err != nil {
		general.InfofV(4, "ensure state failed (probably no devices yet): %v", err)
		return &pluginapi.RemovePodResponse{}, nil
	}

	p.Lock()
	defer p.Unlock()

	// For every resource plugin and custom resource plugin, remove pod from their state
	if err := p.removePod(req.PodUid); err != nil {
		general.ErrorS(err, "remove pod failed with error", "podUID", req.PodUid)
		return nil, err
	}

	return &pluginapi.RemovePodResponse{}, nil
}

// GetResourcesAllocation returns allocation results of corresponding resources
func (p *StaticPolicy) GetResourcesAllocation(
	_ context.Context,
	_ *pluginapi.GetResourcesAllocationRequest,
) (*pluginapi.GetResourcesAllocationResponse, error) {
	general.InfofV(4, "called")
	return &pluginapi.GetResourcesAllocationResponse{}, nil
}

// GetTopologyAwareResources returns allocation results of corresponding resources as topology aware format
func (p *StaticPolicy) GetTopologyAwareResources(
	ctx context.Context,
	req *pluginapi.GetTopologyAwareResourcesRequest,
) (*pluginapi.GetTopologyAwareResourcesResponse, error) {
	general.InfofV(4, "called")
	if req == nil {
		return nil, fmt.Errorf("GetTopologyAwareResources got nil req")
	}

	if err := p.ensureState(""); err != nil {
		return nil, fmt.Errorf("ensure state failed: %v", err)
	}

	p.RLock()
	defer p.RUnlock()

	// Collect all topology-aware resource responses
	allocatedResourcesList := make([]*pluginapi.GetTopologyAwareResourcesResponse, 0)
	for _, resourcePlugin := range p.resourcePlugins {
		pluginResources, err := resourcePlugin.GetTopologyAwareResources(ctx, req.PodUid, req.ContainerName)
		if err != nil {
			general.Errorf("failed to get topology aware resources for plugin %s: %v", resourcePlugin.ResourceName(), err)
			continue
		}

		if pluginResources == nil {
			continue
		}

		// Add all resources from the plugin
		for _, resp := range pluginResources {
			allocatedResourcesList = append(allocatedResourcesList, resp)
		}
	}

	// Merge the respective response into one response
	resp, err := p.mergeTopologyAwareResourcesResponse(req.PodUid, req.ContainerName, allocatedResourcesList)
	if err != nil {
		return nil, fmt.Errorf("failed to merge topology aware resources: %w", err)
	}

	return resp, nil
}

// mergeTopologyAwareResourcesResponse takes the separate topology aware resources response from the different sub-plugins and
// merge them into one response.
func (p *StaticPolicy) mergeTopologyAwareResourcesResponse(
	podUID, containerName string, respList []*pluginapi.GetTopologyAwareResourcesResponse,
) (*pluginapi.GetTopologyAwareResourcesResponse, error) {
	result := &pluginapi.GetTopologyAwareResourcesResponse{
		PodUid: podUID,
		ContainerTopologyAwareResources: &pluginapi.ContainerTopologyAwareResources{
			ContainerName: containerName,
		},
	}

	allocatedResources := make(map[string]*pluginapi.TopologyAwareResource)
	for _, resp := range respList {
		if resp == nil {
			continue
		}

		if result.PodName != "" && result.PodName != resp.PodName {
			general.Errorf("pod name %s not match, expect %s", resp.PodName, result.PodName)
			return nil, fmt.Errorf("pod name %s not match, expect %s", resp.PodName, result.PodName)
		}

		if result.PodNamespace != "" && result.PodNamespace != resp.PodNamespace {
			general.Errorf("pod namespace %s not match, expect %s", resp.PodNamespace, result.PodNamespace)
			return nil, fmt.Errorf("pod namespace %s not match, expect %s", resp.PodNamespace, result.PodNamespace)
		}

		if result.PodName == "" {
			result.PodName = resp.PodName
		}
		if result.PodNamespace == "" {
			result.PodNamespace = resp.PodNamespace
		}

		if resp.ContainerTopologyAwareResources == nil {
			general.Errorf("container topology aware resources is nil for pod %s/%s, namespace %s", podUID, containerName, result.PodNamespace)
			return nil, fmt.Errorf("container topology aware resources is nil for pod %s/%s, namespace %s", podUID, containerName, result.PodNamespace)
		}

		for resourceName, resource := range resp.ContainerTopologyAwareResources.AllocatedResources {
			allocatedResources[resourceName] = resource
		}
	}

	result.ContainerTopologyAwareResources.AllocatedResources = allocatedResources
	return result, nil
}

// GetTopologyAwareAllocatableResources returns corresponding allocatable resources as topology aware format
func (p *StaticPolicy) GetTopologyAwareAllocatableResources(
	ctx context.Context,
	req *pluginapi.GetTopologyAwareAllocatableResourcesRequest,
) (*pluginapi.GetTopologyAwareAllocatableResourcesResponse, error) {
	general.InfofV(4, "called")
	if req == nil {
		return nil, fmt.Errorf("GetTopologyAwareAllocatableResources got nil req")
	}

	// It's possible that ensureState fails because there is no topology information yet.
	// We just log the error and return an empty response to avoid spamming errors,
	// because if state is not initialized, there are no allocatable resources.
	if err := p.ensureState(""); err != nil {
		general.InfofV(4, "ensure state failed (probably no devices yet): %v", err)
		return &pluginapi.GetTopologyAwareAllocatableResourcesResponse{}, nil
	}

	p.RLock()
	defer p.RUnlock()

	// Get topology aware allocatable resources for all resource plugins
	allocatableResources := make(map[string]*pluginapi.AllocatableTopologyAwareResource)
	for _, resourcePlugin := range p.resourcePlugins {
		pluginResources, err := resourcePlugin.GetTopologyAwareAllocatableResources(ctx)
		if err != nil {
			general.Errorf("failed to get topology aware allocatable resources for plugin %s: %v", resourcePlugin.ResourceName(), err)
			continue
		}

		if pluginResources == nil {
			continue
		}

		// Add all resources from the plugin to the response
		for resourceName, allocatableResource := range pluginResources {
			allocatableResources[resourceName] = allocatableResource
		}
	}

	return &pluginapi.GetTopologyAwareAllocatableResourcesResponse{
		AllocatableResources: allocatableResources,
	}, nil
}

// GetResourcePluginOptions returns options to be communicated with Resource Manager
func (p *StaticPolicy) GetResourcePluginOptions(
	context.Context,
	*pluginapi.Empty,
) (*pluginapi.ResourcePluginOptions, error) {
	p.Lock()
	defer p.Unlock()

	// Collect all extra resources from all resource plugins
	collectedExtraResources := sets.NewString()
	for _, rp := range p.resourcePlugins {
		for _, er := range rp.GetExtraResources() {
			collectedExtraResources.Insert(er)
		}
	}

	return &pluginapi.ResourcePluginOptions{
		PreStartRequired:      false,
		WithTopologyAlignment: true,
		NeedReconcile:         false,
		AssociatedDevices:     p.associatedDeviceNames.List(),
		ExtraResources:        collectedExtraResources.List(),
	}, nil
}

// Allocate is called during pod admit so that the resource
// plugin can allocate corresponding resource for the container
// according to resource request
func (p *StaticPolicy) Allocate(
	ctx context.Context,
	req *pluginapi.ResourceRequest,
) (resp *pluginapi.ResourceAllocationResponse, err error) {
	general.InfofV(4, "called")
	if req == nil {
		return nil, fmt.Errorf("Allocate got nil req")
	}

	if err := p.ensureState(req.ResourceName); err != nil {
		return nil, fmt.Errorf("ensure state failed: %v", err)
	}

	p.Lock()
	defer func() {
		if err != nil {
			_ = p.removeContainer(req.PodUid, req.ContainerName, v1.ResourceName(req.ResourceName))
		}
		p.Unlock()
	}()

	resourcePlugin := p.getResourcePlugin(req.ResourceName)
	if resourcePlugin == nil {
		return nil, fmt.Errorf("failed to get resource plugin by name %s", req.ResourceName)
	}

	resp, err = resourcePlugin.Allocate(ctx, req, nil)
	return resp, err
}

// AllocateForPod is called during pod admit so that the resource
// plugin can allocate corresponding resource for the pod
// according to resource request
func (p *StaticPolicy) AllocateForPod(
	_ context.Context,
	req *pluginapi.PodResourceRequest,
) (resp *pluginapi.PodResourceAllocationResponse, err error) {
	return nil, util.ErrNotImplemented
}

// PreStartContainer is called, if indicated by resource plugin during registration phase,
// before each container start. Resource plugin can run resource specific operations
// such as resetting the resource before making resources available to the container
func (p *StaticPolicy) PreStartContainer(
	context.Context,
	*pluginapi.PreStartContainerRequest,
) (*pluginapi.PreStartContainerResponse, error) {
	return &pluginapi.PreStartContainerResponse{}, nil
}

func (p *StaticPolicy) removePod(podUID string) error {
	return p.removeWithUpdate(podUID, func(podResourceEntries state.PodResourceEntries) bool {
		found := false
		for _, podEntries := range podResourceEntries {
			if podEntries[podUID] != nil {
				found = true
			}
			delete(podEntries, podUID)
		}
		return found
	})
}

// removeContainer removes container entry given the specific podUID, container name and resource name.
func (p *StaticPolicy) removeContainer(podUID, containerName string, resourceName v1.ResourceName) error {
	return p.removeWithUpdate(podUID, func(podResourceEntries state.PodResourceEntries) bool {
		found := false
		for resource, podEntries := range podResourceEntries {
			if resourceName != resource {
				continue
			}

			if _, ok := podEntries[podUID]; !ok {
				continue
			}

			if _, ok := podEntries[podUID][containerName]; ok {
				found = true
			}
			delete(podEntries[podUID], containerName)
		}
		return found
	})
}

func (p *StaticPolicy) removeWithUpdate(
	podUID string, removeFn func(podResourceEntries state.PodResourceEntries) bool,
) error {
	podResourceEntries := p.GetState().GetPodResourceEntries()

	found := removeFn(podResourceEntries)
	if !found {
		return nil
	}

	machineState, err := p.GenerateMachineStateFromPodEntries(podResourceEntries)
	if err != nil {
		general.Errorf("pod: %s, GenerateMachineStateFromPodEntries failed with error: %v", podUID, err)
		return fmt.Errorf("calculate machineState by updated pod entries failed with error: %v", err)
	}

	p.GetState().SetPodResourceEntries(podResourceEntries, false)
	p.GetState().SetMachineState(machineState, false)

	if err := p.GetState().StoreState(); err != nil {
		general.Errorf("store state failed with error: %v", err)
		return err
	}

	return nil
}

// clearResidualState is used to clean residual pods in local state
func (p *StaticPolicy) clearResidualState(
	_ *config.Configuration,
	_ interface{},
	_ *dynamicconfig.DynamicAgentConfiguration,
	_ metrics.MetricEmitter,
	_ *metaserver.MetaServer,
) {
	general.Infof("exec")
	var (
		err     error
		podList []*v1.Pod
	)
	residualSet := make(map[string]bool)

	defer func() {
		_ = general.UpdateHealthzStateByError(gpuconsts.ClearResidualState, err)
	}()

	if p.MetaServer == nil {
		general.Errorf("nil metaServer")
		return
	}

	if p.GetState() == nil {
		return
	}

	ctx := context.Background()
	podList, err = p.MetaServer.GetPodList(ctx, native.PodIsActive)
	if err != nil {
		general.Errorf("get pod list failed: %v", err)
		return
	}

	podSet := sets.NewString()
	for _, pod := range podList {
		podSet.Insert(fmt.Sprintf("%v", pod.UID))
	}

	p.Lock()
	defer p.Unlock()

	podResourceEntries := p.GetState().GetPodResourceEntries()
	for _, podEntries := range podResourceEntries {
		for podUID := range podEntries {
			if !podSet.Has(podUID) {
				residualSet[podUID] = true
				p.residualHitMap[podUID] += 1
				general.Infof("found pod: %s with state but doesn't show up in pod watcher, hit count: %d", podUID, p.residualHitMap[podUID])
			}
		}
	}

	podsToDelete := sets.NewString()
	for podUID, hitCount := range p.residualHitMap {
		if !residualSet[podUID] {
			general.Infof("already found pod: %s in pod watcher or its state is cleared, delete it from residualHitMap", podUID)
			delete(p.residualHitMap, podUID)
			continue
		}

		if time.Duration(hitCount)*gpuconsts.StateCheckPeriod >= gpuconsts.MaxResidualTime {
			podsToDelete.Insert(podUID)
		}
	}

	if podsToDelete.Len() > 0 {
		for {
			podUID, found := podsToDelete.PopAny()
			if !found {
				break
			}

			general.Infof("clear residual pod: %s in state", podUID)
			podResourceEntries.RemovePod(podUID)
		}

		machineState, err := p.GenerateMachineStateFromPodEntries(podResourceEntries)
		if err != nil {
			general.Errorf("GenerateMachineStateFromPodEntries failed with error: %v", err)
			return
		}

		p.GetState().SetPodResourceEntries(podResourceEntries, false)
		p.GetState().SetMachineState(machineState, false)

		err = p.GetState().StoreState()
		if err != nil {
			general.Errorf("store state failed: %v", err)
			return
		}
	}
}

func (p *StaticPolicy) UpdateAllocatableAssociatedDevices(
	ctx context.Context, request *pluginapi.UpdateAllocatableAssociatedDevicesRequest,
) (*pluginapi.UpdateAllocatableAssociatedDevicesResponse, error) {
	general.InfofV(4, "called")
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}

	customDevicePlugin := p.getCustomDevicePlugin(request.DeviceName)
	if customDevicePlugin == nil {
		return nil, fmt.Errorf("no custom device plugin found for device %s", request.DeviceName)
	}

	p.Lock()
	defer p.Unlock()

	previousTopology, _ := p.DeviceTopologyRegistry.GetDeviceTopology(request.DeviceName)
	if previousTopology == nil {
		// Before the first inventory update, there are no known devices.
		previousTopology = &machine.DeviceTopology{Devices: make(map[string]machine.DeviceInfo)}
	} else {
		previousTopology = previousTopology.Clone()
	}
	resp, err := customDevicePlugin.UpdateAllocatableAssociatedDevices(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("custom device plugin UpdateAllocatableAssociatedDevices failed with error: %v", err)
	}
	if err := p.rebuildAndStoreMachineState(); err != nil {
		if rollbackErr := p.DeviceTopologyRegistry.SetDeviceTopology(request.DeviceName, previousTopology); rollbackErr != nil {
			return nil, fmt.Errorf("%w; failed to restore previous device topology: %v", err, rollbackErr)
		}
		return nil, err
	}
	return resp, nil
}

// rebuildAndStoreMachineState reconciles resource states with the current topology.
// The caller must hold the policy write lock.
func (p *StaticPolicy) rebuildAndStoreMachineState() error {
	stateImpl := p.GetState()
	if stateImpl == nil {
		return nil // Initialization reads the updated topology registry.
	}

	previous := stateImpl.GetMachineState()
	machineState := make(state.AllocationResourcesMap, len(previous))
	for name, devices := range previous {
		machineState[name] = devices
	}
	entries := stateImpl.GetPodResourceEntries()
	for resourceName, generator := range p.DefaultResourceStateGeneratorRegistry.GetGenerators() {
		name := v1.ResourceName(resourceName)
		if generator == nil {
			return fmt.Errorf("could not find generator for resource %s", name)
		}
		_, hasState := machineState[name]
		_, hasEntries := entries[name]
		if !generator.MustInitDefaultResourceState() && !hasState && !hasEntries {
			continue
		}
		// We only rebuild the resource state if there are pod entries for this resource.
		devices, err := state.GenerateResourceStateFromPodEntries(entries[name], generator, machineState[name])
		if err != nil {
			return fmt.Errorf("rebuild resource %s: %w", name, err)
		}
		machineState[name] = devices
	}
	stateImpl.SetMachineState(machineState, false)
	if err := stateImpl.StoreState(); err != nil {
		stateImpl.SetMachineState(previous, false)
		return fmt.Errorf("persist GPU machine state: %w", err)
	}
	return nil
}

func (p *StaticPolicy) GetAssociatedDeviceTopologyHints(
	ctx context.Context, req *pluginapi.AssociatedDeviceRequest,
) (resp *pluginapi.AssociatedDeviceHintsResponse, respErr error) {
	general.InfofV(4, "called")
	if req == nil {
		return nil, fmt.Errorf("request is nil")
	}

	defer func() {
		if respErr != nil {
			metricTags := []metrics.MetricTag{
				{Key: "error_message", Val: metric.MetricTagValueFormat(respErr)},
				{Key: "device_name", Val: req.DeviceName},
				{Key: "accompany_resource_name", Val: req.AccompanyResourceName},
			}
			_ = p.emitter.StoreInt64(util.MetricNameGetAssociatedDeviceTopologyHintsFailed, 1, metrics.MetricTypeNameRaw, metricTags...)
		}
	}()

	if err := p.ensureState(req.DeviceName); err != nil {
		return nil, fmt.Errorf("ensure state failed: %v", err)
	}

	p.RLock()
	defer p.RUnlock()

	customDevicePlugin := p.getCustomDevicePlugin(req.DeviceName)
	if customDevicePlugin == nil {
		return nil, fmt.Errorf("no custom device plugin found for device %s", req.DeviceName)
	}

	resp, err := customDevicePlugin.GetAssociatedDeviceTopologyHints(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("custom device plugin GetAssociatedDeviceTopologyHints failed with error: %v", err)
	}

	return resp, nil
}

// AllocateAssociatedDevice allocates a device in this sequence:
// 1. Find the resource plugin that corresponds to the accompanyResourceName and allocate
// 2. Find the custom device plugin that corresponds to the deviceName and allocate
func (p *StaticPolicy) AllocateAssociatedDevice(
	ctx context.Context, req *pluginapi.AssociatedDeviceRequest,
) (resp *pluginapi.AssociatedDeviceAllocationResponse, respErr error) {
	general.InfofV(4, "called")

	var isPreAllocateResourcePlugin bool
	var isPreAllocateCustomDevicePlugin bool
	if req == nil || req.ResourceRequest == nil || req.DeviceRequest == nil {
		return nil, fmt.Errorf("req is nil")
	}

	startTime := time.Now()

	if err := p.ensureState(req.DeviceName); err != nil {
		return nil, fmt.Errorf("ensure state failed: %v", err)
	}
	if req.AccompanyResourceName != "" {
		if err := p.ensureState(req.AccompanyResourceName); err != nil {
			return nil, fmt.Errorf("ensure state for accompany resource failed: %v", err)
		}
	}

	p.Lock()
	defer func() {
		// Reset state for accompany resource and target resource if there is an error
		if respErr != nil {
			if isPreAllocateResourcePlugin {
				_ = p.removeContainer(req.ResourceRequest.PodUid, req.ResourceRequest.ContainerName, v1.ResourceName(req.AccompanyResourceName))
			}
			if isPreAllocateCustomDevicePlugin {
				preAllocateDeviceType := gpuutil.ResolveResourceName(p.GetDeviceNameToTypeMap(), req.AccompanyResourceName, false)
				if preAllocateDeviceType != "" {
					_ = p.removeContainer(req.ResourceRequest.PodUid, req.ResourceRequest.ContainerName, v1.ResourceName(preAllocateDeviceType))
				}
			}
			deviceType := gpuutil.ResolveResourceName(p.GetDeviceNameToTypeMap(), req.DeviceName, false)
			if deviceType != "" {
				_ = p.removeContainer(req.ResourceRequest.PodUid, req.ResourceRequest.ContainerName, v1.ResourceName(deviceType))
			}

			metricTags := []metrics.MetricTag{
				{Key: "error_message", Val: metric.MetricTagValueFormat(respErr)},
				{Key: "device_name", Val: req.DeviceName},
				{Key: "accompany_resource_name", Val: req.AccompanyResourceName},
			}
			_ = p.emitter.StoreInt64(util.MetricNameAllocateAssociatedDeviceFailed, 1, metrics.MetricTypeNameRaw, metricTags...)
		}
		p.Unlock()

		elapsed := time.Since(startTime)
		_ = p.emitter.StoreFloat64(util.MetricNameAllocateAssociatedDeviceDuration,
			float64(elapsed)/float64(time.Millisecond), metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: "deviceName", Val: req.DeviceName},
			metrics.MetricTag{Key: "accompanyResourceName", Val: req.AccompanyResourceName},
			metrics.MetricTag{Key: "success", Val: strconv.FormatBool(respErr == nil)},
		)
		general.InfoS("finished",
			"duration", elapsed,
			"podUID", req.ResourceRequest.PodUid,
			"containerName", req.ResourceRequest.ContainerName,
			"deviceName", req.DeviceName,
			"accompanyResourceName", req.AccompanyResourceName,
		)
	}()

	// Find the target device that we want to allocate for
	var targetDeviceReq *pluginapi.DeviceRequest
	for _, deviceRequest := range req.DeviceRequest {
		if deviceRequest.DeviceName == req.DeviceName {
			targetDeviceReq = deviceRequest
		}
	}

	if targetDeviceReq == nil {
		return nil, fmt.Errorf("no target device plugin found for target device %s", req.DeviceName)
	}

	// Allocate pre-allocate resource first
	// Check if pre-allocate resource maps to a resource plugin; if it does, allocate it first
	preAllocateResourcePlugin := p.getResourcePlugin(req.AccompanyResourceName)
	if preAllocateResourcePlugin != nil {
		_, err := preAllocateResourcePlugin.Allocate(ctx, req.ResourceRequest, targetDeviceReq)
		if err != nil {
			return nil, fmt.Errorf("allocate pre-allocate resource %s failed with error: %v", req.AccompanyResourceName, err)
		}
		isPreAllocateResourcePlugin = true
	} else {
		// Pre-allocate resource maps to a custom device plugin; allocate for it
		preAllocateCustomDevicePlugin := p.getCustomDevicePlugin(req.AccompanyResourceName)
		if preAllocateCustomDevicePlugin != nil {
			// Get device request for pre-allocate device
			var preAllocateDeviceReq *pluginapi.DeviceRequest
			for _, deviceRequest := range req.DeviceRequest {
				if deviceRequest.DeviceName == req.AccompanyResourceName {
					preAllocateDeviceReq = deviceRequest
				}
			}

			if preAllocateDeviceReq == nil {
				return nil, fmt.Errorf("nil accompany device request")
			}

			// Allocate the accompany device first
			_, err := p.allocateAssociatedDevice(ctx, preAllocateCustomDevicePlugin, req.ResourceRequest, preAllocateDeviceReq, "")
			if err != nil {
				return nil, fmt.Errorf("AllocateAssociatedDevice accompany resource %s failed with error: %v", req.AccompanyResourceName, err)
			}
			isPreAllocateCustomDevicePlugin = true
		}
	}

	// Allocate target custom device
	targetCustomDevicePlugin := p.getCustomDevicePlugin(req.DeviceName)
	if targetCustomDevicePlugin == nil {
		return nil, fmt.Errorf("no custom device plugin found for target device %s", req.DeviceName)
	}

	return p.allocateAssociatedDevice(ctx, targetCustomDevicePlugin, req.ResourceRequest, targetDeviceReq, req.AccompanyResourceName)
}

// allocateAssociatedDevice does preallocation of the associated resource before allocating the device itself.
func (p *StaticPolicy) allocateAssociatedDevice(
	ctx context.Context, devicePlugin customdeviceplugin.CustomDevicePlugin,
	resReq *pluginapi.ResourceRequest, deviceReq *pluginapi.DeviceRequest, preAllocateResourceName string,
) (*pluginapi.AssociatedDeviceAllocationResponse, error) {
	defaultPreAllocateResourceName := devicePlugin.DefaultPreAllocateResourceName()
	if defaultPreAllocateResourceName != "" && preAllocateResourceName != defaultPreAllocateResourceName {
		preAllocateResourcePlugin := p.getResourcePlugin(defaultPreAllocateResourceName)
		if preAllocateResourcePlugin != nil {
			_, err := preAllocateResourcePlugin.Allocate(ctx, resReq, deviceReq)
			if err != nil {
				_ = p.removeContainer(resReq.PodUid, resReq.ContainerName, v1.ResourceName(defaultPreAllocateResourceName))
				return nil, fmt.Errorf("allocate accompany resource %s failed with error: %v", defaultPreAllocateResourceName, err)
			}
		}
	}

	return devicePlugin.AllocateAssociatedDevice(ctx, resReq, deviceReq, preAllocateResourceName)
}

func (p *StaticPolicy) registerDefaultResourcePlugins() error {
	allInitFuncs := resourcepluginregistry.GetRegisteredResourcePlugin()
	for _, initFunc := range allInitFuncs {
		resourcePlugin := initFunc(p.BasePlugin)
		p.resourcePlugins[resourcePlugin.ResourceName()] = resourcePlugin
		general.Infof("Registered resource plugin: %s", resourcePlugin.ResourceName())
	}

	return nil
}

func (p *StaticPolicy) registerDefaultCustomDevicePlugins() error {
	allInitFuncs := devicepluginregistry.GetRegisteredCustomDevicePlugin()
	for name := range allInitFuncs {
		initFunc := allInitFuncs[name]
		customDevicePlugin := initFunc(p.BasePlugin)
		deviceNames := customDevicePlugin.DeviceNames()
		for _, deviceName := range deviceNames {
			p.customDevicePlugins[deviceName] = customDevicePlugin
			p.associatedDeviceNames.Insert(deviceName)
		}
	}
	return nil
}

func (p *StaticPolicy) getResourcePlugin(resourceName string) resourceplugin.ResourcePlugin {
	resourcePlugin := p.resourcePlugins[resourceName]
	return resourcePlugin
}

func (p *StaticPolicy) getCustomDevicePlugin(deviceName string) customdeviceplugin.CustomDevicePlugin {
	customDevicePlugin := p.customDevicePlugins[deviceName]
	return customDevicePlugin
}

func (p *StaticPolicy) RegisterResourcePlugin(resourcePlugin resourceplugin.ResourcePlugin) {
	p.resourcePlugins[resourcePlugin.ResourceName()] = resourcePlugin
}

func (p *StaticPolicy) RegisterCustomDevicePlugin(plugin customdeviceplugin.CustomDevicePlugin) {
	deviceNames := plugin.DeviceNames()
	for _, deviceName := range deviceNames {
		p.customDevicePlugins[deviceName] = plugin
		p.associatedDeviceNames.Insert(deviceName)
	}
}
