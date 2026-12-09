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

package dynamicpolicy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	pluginapi "k8s.io/kubelet/pkg/apis/resourceplugin/v1alpha1"
	maputil "k8s.io/kubernetes/pkg/util/maps"
	"k8s.io/utils/clock"

	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-api/pkg/plugins/skeleton"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/advisorsvc"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	memconsts "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/oom"
	memoryreactor "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/reactor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/state"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/fragmem"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/hostwatermark"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/logcache"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/numacompact"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/handlers/sockmem"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util/reactor"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/periodicalhandler"
	"github.com/kubewharf/katalyst-core/pkg/config"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
	qrmconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/qrm"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/asyncworker"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	"github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
	"github.com/kubewharf/katalyst-core/pkg/util/process"
	"github.com/kubewharf/katalyst-core/pkg/util/reclaim"
	"github.com/kubewharf/katalyst-core/pkg/util/timemonitor"
)

const (
	MemoryResourcePluginPolicyNameDynamic = string(apiconsts.ResourcePluginPolicyNameDynamic)

	memoryPluginStateFileName                   = "memory_plugin_state"
	memoryPluginAsyncWorkersName                = "qrm_memory_plugin_async_workers"
	memoryPluginAsyncWorkTopicDropCache         = "qrm_memory_plugin_drop_cache"
	memoryPluginAsyncWorkTopicMovePage          = "qrm_memory_plugin_move_page"
	memoryPluginAsyncWorkTopicMemoryOffloading  = "qrm_memory_plugin_mem_offload"
	memoryPluginAsyncWorkTopicDyingMemcgReclaim = "qrm_memory_plugin_dying_memcg_reclaim"

	dropCacheTimeoutSeconds = 30
)

const (
	memsetCheckPeriod          = 10 * time.Second
	stateCheckPeriod           = 30 * time.Second
	maxResidualTime            = 5 * time.Minute
	setMemoryMigratePeriod     = 5 * time.Second
	applyCgroupPeriod          = 5 * time.Second
	setExtraControlKnobsPeriod = 5 * time.Second
	clearOOMPriorityPeriod     = 1 * time.Hour
	syncOOMPriorityPeriod      = 5 * time.Second

	healthCheckTolerationTimes = 3

	defaultAsyncWorkLimit = 8
	movePagesWorkLimit    = 2
)

// AllocationHook is a hook function which can be registered and called when allocationInfo changes.
// It is designed to intercept state updates and perform actions like injecting or updating annotations
// (e.g., NUMA topology information) based on the differences between old and new allocation info.
type AllocationHook func(resourceName v1.ResourceName, oldAllocationInfo, newAllocationInfo *state.AllocationInfo) error

type DynamicPolicy struct {
	sync.RWMutex
	pluginapi.UnimplementedResourcePluginServer

	stopCh                  chan struct{}
	started                 bool
	dynamicConf             *dynamicconfig.DynamicAgentConfiguration
	qosConfig               *generic.QoSConfiguration
	extraControlKnobConfigs commonstate.ExtraControlKnobConfigs

	// emitter is used to emit metrics.
	// metaServer is used to collect metadata universal metaServer.
	emitter    metrics.MetricEmitter
	metaServer *metaserver.MetaServer

	advisorClient      advisorsvc.AdvisorServiceClient
	advisorConn        *grpc.ClientConn
	advisorMonitor     *timemonitor.TimeMonitor
	featureGateManager featuregatenegotiation.FeatureGateManager

	// resctrlHinter is in charge of resctrl FS hints for mon group layout customizations
	resctrlHinter ResctrlHinter

	topology *machine.CPUTopology
	state    state.State

	migrateMemoryLock sync.Mutex
	migratingMemory   map[string]map[string]bool
	residualHitMap    map[string]int64

	allocationHandlers  map[string]util.AllocationHandler
	hintHandlers        map[string]util.HintHandler
	enhancementHandlers util.ResourceEnhancementHandlerMap

	extraStateFileAbsPath string
	name                  string

	podDebugAnnoKeys      []string
	podAnnotationKeptKeys []string
	podLabelKeptKeys      []string

	asyncWorkers *asyncworker.AsyncWorkers
	// defaultAsyncLimitedWorkers is general workers with default limit.
	// asyncLimitedWorkersMap is workers map for plugin can define its own limit.
	defaultAsyncLimitedWorkers *asyncworker.AsyncLimitedWorkers
	asyncLimitedWorkersMap     map[string]*asyncworker.AsyncLimitedWorkers
	advisorMemoryKnobsLock     sync.Mutex
	advisorMemoryKnobs         map[string]*advisorMemoryKnobs
	advisorMemoryKnobsStopCh   <-chan struct{}

	enableSettingMemoryMigrate bool
	enableSettingSockMem       bool
	enableMemoryAdvisor        bool
	getAdviceInterval          time.Duration
	memoryAdvisorSocketAbsPath string
	memoryPluginSocketAbsPath  string

	enableOOMPriority        bool
	oomPriorityMapPinnedPath string
	oomPriorityMapLock       sync.Mutex
	oomPriorityMap           *ebpf.Map

	enableEvictingLogCache  bool
	logCacheEvictionManager logcache.Manager

	// numaMemCompactCheckInterval is the configurable scanning period of the numacompact
	// NumaMemCompact handler.
	numaMemCompactCheckInterval time.Duration

	enableReclaimNUMABinding                      bool
	enableSNBHighNumaPreference                   bool
	enableNonBindingShareCoresMemoryResourceCheck bool
	enableReclaimedResourceAllocatableReporting   bool

	numaAllocationReactor                         reactor.AllocationReactor
	numaBindResultResourceAllocationAnnotationKey string
	topologyAllocationAnnotationKey               string
	allocationHooks                               []AllocationHook

	extraResourceNames []string

	reclaimConsumersForKCNR []string

	// cgroupOps bundles cgroup filesystem calls used by advisor handlers.
	// It is wired to the real cgroupmgr functions in NewDynamicPolicy and may
	// be replaced by tests via SetCgroupOpsForTest.
	cgroupOps *cgroupOps

	// addAsyncWorkFn is a test hook for capturing advisor work without starting workers.
	// Production handlers select the topic-specific limited worker.
	addAsyncWorkFn func(work *asyncworker.Work, policy asyncworker.DuplicateWorkPolicy) error
}

func NewDynamicPolicy(agentCtx *agent.GenericContext, conf *config.Configuration,
	_ interface{}, agentName string,
) (bool, agent.Component, error) {
	resourcesReservedMemory, err := getResourcesReservedMemory(conf, agentCtx.MetaServer, agentCtx.MachineInfo, conf.ExtraMemoryResources)
	if err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("getReservedMemoryFromOptions failed with error: %v", err)
	}

	wrappedEmitter := agentCtx.EmitterPool.GetDefaultMetricsEmitter().WithTags(agentName, metrics.MetricTag{
		Key: util.QRMPluginPolicyTagName,
		Val: memconsts.MemoryResourcePluginPolicyNameDynamic,
	})

	if err := agentCtx.ConfigurationManager.AddConfigWatcher(crd.AdminQoSConfigurationGVR); err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("register memory policy dynamic configuration: %w", err)
	}

	stateImpl, err := state.NewCheckpointState(conf.StateDirectoryConfiguration, memoryPluginStateFileName,
		memconsts.MemoryResourcePluginPolicyNameDynamic, agentCtx.CPUTopology, agentCtx.MachineInfo, agentCtx.MemoryTopology, resourcesReservedMemory, conf.SkipMemoryStateCorruption,
		wrappedEmitter, conf.ExtraMemoryResources,
	)
	if err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("NewCheckpointState failed with error: %v", err)
	}

	extraControlKnobConfigs := make(commonstate.ExtraControlKnobConfigs)
	if len(conf.ExtraControlKnobConfigFile) > 0 {
		extraControlKnobConfigs, err = commonstate.LoadExtraControlKnobConfigs(conf.ExtraControlKnobConfigFile)
		if err != nil {
			return false, agent.ComponentStub{}, fmt.Errorf("loadExtraControlKnobConfigs failed with error: %v", err)
		}
	} else {
		general.Infof("empty ExtraControlKnobConfigFile, initialize empty extraControlKnobConfigs")
	}

	state.SetReadonlyState(stateImpl)
	state.SetReadWriteState(stateImpl)

	policyImplement := &DynamicPolicy{
		topology:                    agentCtx.CPUTopology,
		dynamicConf:                 conf.DynamicAgentConfiguration,
		qosConfig:                   conf.QoSConfiguration,
		emitter:                     wrappedEmitter,
		metaServer:                  agentCtx.MetaServer,
		state:                       stateImpl,
		stopCh:                      make(chan struct{}),
		migratingMemory:             make(map[string]map[string]bool),
		residualHitMap:              make(map[string]int64),
		featureGateManager:          featuregatenegotiation.NewFeatureGateManager(conf),
		enhancementHandlers:         make(util.ResourceEnhancementHandlerMap),
		extraStateFileAbsPath:       conf.ExtraStateFileAbsPath,
		name:                        fmt.Sprintf("%s_%s", agentName, memconsts.MemoryResourcePluginPolicyNameDynamic),
		podDebugAnnoKeys:            conf.PodDebugAnnoKeys,
		podAnnotationKeptKeys:       conf.PodAnnotationKeptKeys,
		podLabelKeptKeys:            conf.PodLabelKeptKeys,
		asyncWorkers:                asyncworker.NewAsyncWorkers(memoryPluginAsyncWorkersName, wrappedEmitter),
		defaultAsyncLimitedWorkers:  asyncworker.NewAsyncLimitedWorkers(memoryPluginAsyncWorkersName, defaultAsyncWorkLimit, wrappedEmitter),
		cgroupOps:                   newCgroupOps(),
		enableSettingMemoryMigrate:  conf.EnableSettingMemoryMigrate,
		enableSettingSockMem:        conf.EnableSettingSockMem,
		enableMemoryAdvisor:         conf.EnableMemoryAdvisor,
		getAdviceInterval:           conf.GetAdviceInterval,
		memoryAdvisorSocketAbsPath:  conf.MemoryAdvisorSocketAbsPath,
		memoryPluginSocketAbsPath:   conf.MemoryPluginSocketAbsPath,
		extraControlKnobConfigs:     extraControlKnobConfigs, // [TODO]: support modifying extraControlKnobConfigs by KCC
		enableOOMPriority:           conf.EnableOOMPriority,
		oomPriorityMapPinnedPath:    conf.OOMPriorityPinnedMapAbsPath,
		enableEvictingLogCache:      conf.EnableEvictingLogCache,
		numaMemCompactCheckInterval: conf.NumaMemCompactCheckInterval,
		enableReclaimNUMABinding:    conf.EnableReclaimNUMABinding,
		enableSNBHighNumaPreference: conf.EnableSNBHighNumaPreference,
		enableReclaimedResourceAllocatableReporting: conf.EnableReclaimedResourceAllocatableReporting,
		resctrlHinter: newResctrlHinter(
			conf.ResctrlConfig,
			conf.DynamicAgentConfiguration,
			wrappedEmitter,
			stateImpl,
		),
		enableNonBindingShareCoresMemoryResourceCheck: conf.EnableNonBindingShareCoresMemoryResourceCheck,
		numaBindResultResourceAllocationAnnotationKey: conf.NUMABindResultResourceAllocationAnnotationKey,
		topologyAllocationAnnotationKey:               conf.TopologyAllocationAnnotationKey,
		extraResourceNames:                            conf.ExtraMemoryResources,
		reclaimConsumersForKCNR:                       conf.ReclaimConsumersForKCNR,
	}

	policyImplement.RegisterAllocationHook(policyImplement.topologyAllocationHook)

	policyImplement.allocationHandlers = map[string]util.AllocationHandler{
		apiconsts.PodAnnotationQoSLevelSharedCores:    policyImplement.sharedCoresAllocationHandler,
		apiconsts.PodAnnotationQoSLevelDedicatedCores: policyImplement.dedicatedCoresAllocationHandler,
		apiconsts.PodAnnotationQoSLevelReclaimedCores: policyImplement.reclaimedCoresAllocationHandler,
		apiconsts.PodAnnotationQoSLevelSystemCores:    policyImplement.systemCoresAllocationHandler,
	}

	policyImplement.hintHandlers = map[string]util.HintHandler{
		apiconsts.PodAnnotationQoSLevelSharedCores:    policyImplement.sharedCoresHintHandler,
		apiconsts.PodAnnotationQoSLevelDedicatedCores: policyImplement.dedicatedCoresHintHandler,
		apiconsts.PodAnnotationQoSLevelReclaimedCores: policyImplement.reclaimedCoresHintHandler,
		apiconsts.PodAnnotationQoSLevelSystemCores:    policyImplement.systemCoresHintHandler,
	}

	policyImplement.asyncLimitedWorkersMap = map[string]*asyncworker.AsyncLimitedWorkers{
		memoryPluginAsyncWorkTopicMovePage:    asyncworker.NewAsyncLimitedWorkers(memoryPluginAsyncWorkTopicMovePage, movePagesWorkLimit, wrappedEmitter),
		memoryPluginAsyncWorkTopicMemoryKnobs: asyncworker.NewAsyncLimitedWorkers(memoryPluginAsyncWorkTopicMemoryKnobs, defaultAsyncWorkLimit, wrappedEmitter),
	}

	if policyImplement.enableOOMPriority {
		policyImplement.enhancementHandlers.Register(apiconsts.QRMPhaseRemovePod,
			apiconsts.PodAnnotationMemoryEnhancementOOMPriority, policyImplement.clearOOMPriority)
	}

	pluginWrapper, err := skeleton.NewRegistrationPluginWrapper(policyImplement, conf.QRMPluginSocketDirs,
		func(key string, value int64) {
			_ = wrappedEmitter.StoreInt64(key, value, metrics.MetricTypeNameRaw)
		})
	if err != nil {
		return false, agent.ComponentStub{}, fmt.Errorf("dynamic policy new plugin wrapper failed with error: %v", err)
	}

	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyMemoryLimitInBytes,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorMemoryLimits),
		memoryadvisor.ControlKnobKeyMemoryHigh)
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyCPUSetMems,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorCPUSetMems))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyDropCache,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorDropCache))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobReclaimedMemorySize,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorMemoryProvisions))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyBalanceNumaMemory,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleNumaMemoryBalance))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnowKeyMemoryOffloading,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorMemoryOffloading))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnobKeyMemoryNUMAHeadroom,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorMemoryNUMAHeadroom))
	memoryadvisor.RegisterControlKnobHandler(memoryadvisor.ControlKnowKeyDyingMemcgReclaim,
		memoryadvisor.ControlKnobHandlerWithChecker(policyImplement.handleAdvisorDyingMemcgReclaim))

	if policyImplement.enableEvictingLogCache {
		policyImplement.logCacheEvictionManager = logcache.NewManager(conf, agentCtx.MetaServer)
	}

	policyImplement.numaAllocationReactor = reactor.DummyAllocationReactor{}
	if conf.EnableNUMAAllocationReactor {
		policyImplement.numaAllocationReactor = memoryreactor.NewNUMAPodAllocationReactor(
			reactor.NewPodAllocationReactor(
				agentCtx.MetaServer.PodFetcher,
				agentCtx.Client.KubeClient,
			))
	}

	return true, &agent.PluginWrapper{GenericPlugin: pluginWrapper}, nil
}

func (p *DynamicPolicy) registerControlKnobHandlerCheckRules() {
	general.RegisterReportCheck(memconsts.DropCache, 0, general.HealthzCheckStateReady)
}

func (p *DynamicPolicy) Start() (err error) {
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

	p.registerControlKnobHandlerCheckRules()
	go wait.Until(func() {
		_ = p.emitter.StoreInt64(util.MetricNameHeartBeat, 1, metrics.MetricTypeNameRaw)
	}, time.Second*30, p.stopCh)

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.ClearResidualState,
		general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		p.clearResidualState, stateCheckPeriod, healthCheckTolerationTimes)
	if err != nil {
		general.Errorf("start %v failed, err: %v", memconsts.ClearResidualState, err)
	}

	// TODO: we should remove this healthy check when we support inplace update resize in all clusters.
	syncMemoryStatusFromSpec := func(_ *config.Configuration,
		_ interface{},
		_ *dynamicconfig.DynamicAgentConfiguration,
		_ metrics.MetricEmitter,
		_ *metaserver.MetaServer,
	) {
		p.Lock()
		defer func() {
			p.Unlock()
		}()
		if err := p.adjustAllocationEntries(true); err != nil {
			general.Warningf("failed to sync memory state from pod spec: %q", err)
		} else {
			general.Warningf("sync memory state from pod spec successfully")
		}
	}
	err = periodicalhandler.RegisterPeriodicalHandler(qrm.QRMMemoryPluginPeriodicalHandlerGroupName, memconsts.SyncMemoryStateFromSpec,
		syncMemoryStatusFromSpec, stateCheckPeriod)
	if err != nil {
		general.Errorf("start %v failed, err: %v", memconsts.SyncMemoryStateFromSpec, err)
	}

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.CheckMemSet, general.HealthzCheckStateNotReady,
		qrm.QRMMemoryPluginPeriodicalHandlerGroupName, p.checkMemorySet, memsetCheckPeriod, healthCheckTolerationTimes)
	if err != nil {
		general.Errorf("start %v failed, err: %v", memconsts.CheckMemSet, err)
	}

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.ApplyExternalCGParams, general.HealthzCheckStateNotReady,
		qrm.QRMMemoryPluginPeriodicalHandlerGroupName, p.applyExternalCgroupParams, applyCgroupPeriod, healthCheckTolerationTimes)
	if err != nil {
		general.Errorf("start %v failed, err: %v", memconsts.ApplyExternalCGParams, err)
	}

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.SetExtraControlKnob, general.HealthzCheckStateNotReady,
		qrm.QRMMemoryPluginPeriodicalHandlerGroupName, p.setExtraControlKnobByConfigs, setExtraControlKnobsPeriod, healthCheckTolerationTimes)
	if err != nil {
		general.Errorf("start %v failed, err: %v", memconsts.SetExtraControlKnob, err)
	}

	err = p.asyncWorkers.Start(p.stopCh)
	if err != nil {
		general.Errorf("start async worker failed, err: %v", err)
	}
	err = p.defaultAsyncLimitedWorkers.Start(p.stopCh)
	if err != nil {
		general.Errorf("start async limited worker failed, err: %v", err)
	}

	for name, workers := range p.asyncLimitedWorkersMap {
		err = workers.Start(p.stopCh)
		if err != nil {
			general.Errorf("start async limited worker for plugin %s failed, err: %v", name, err)
		}
	}

	if p.enableSettingMemoryMigrate {
		general.Infof("setMemoryMigrate enabled")
		go wait.Until(p.setMemoryMigrate, setMemoryMigratePeriod, p.stopCh)
	}

	if p.enableOOMPriority {
		general.Infof("OOM priority enabled")
		go p.PollOOMBPFInit(p.stopCh)

		err := periodicalhandler.RegisterPeriodicalHandler(qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
			oom.ClearResidualOOMPriorityPeriodicalHandlerName, p.clearResidualOOMPriority, clearOOMPriorityPeriod)
		if err != nil {
			general.Infof("register clearResidualOOMPriority failed, err=%v", err)
		}

		err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.OOMPriority, general.HealthzCheckStateNotReady,
			qrm.QRMMemoryPluginPeriodicalHandlerGroupName, p.syncOOMPriority, syncOOMPriorityPeriod, healthCheckTolerationTimes)
		if err != nil {
			general.Infof("register syncOOMPriority failed, err=%v", err)
		}
	}

	if p.enableSettingSockMem {
		general.Infof("setSockMem enabled")
		err := periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.SetSockMem,
			general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
			sockmem.SetSockMemLimit, 240*time.Second, healthCheckTolerationTimes)
		if err != nil {
			general.Infof("setSockMem failed, err=%v", err)
		}
	}

	if p.enableEvictingLogCache {
		general.Infof("evictLogCache enabled")
		err := periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.EvictLogCache,
			general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
			p.logCacheEvictionManager.EvictLogCache, 600*time.Second, healthCheckTolerationTimes)
		if err != nil {
			general.Errorf("evictLogCache failed, err=%v", err)
		}
	}

	// The handlers for SetMemCompact, NumaMemCompact, SetMemTHP, SetHostWatermark are always registered,
	// whether they are enabled or not is determined by dynamically configured enable flags (EnableFragMem,
	// EnableNumaMemCompact or EnableHostWatermark).
	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.SetMemCompact,
		general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		fragmem.SetMemCompact, 1800*time.Second, healthCheckTolerationTimes)
	if err != nil {
		general.Infof("setFragMem failed, err=%v", err)
	}

	// Parameter I/O does not participate in Agent readiness.
	err = periodicalhandler.RegisterPeriodicalHandler(qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		memconsts.SetVMCompactionProactiveness, fragmem.SetVMCompactionProactiveness, 15*time.Second)
	if err != nil {
		general.Errorf("setVMCompactionProactiveness failed, err=%v", err)
	}

	// NumaMemCompact proactively compacts memory on idle NUMA nodes. It is a standalone feature,
	// independent of fragmem, and both may take effect simultaneously. Its scanning period is
	// configurable via the static flag; the dynamic EnableNumaMemCompact switch gates the work.
	numaMemCompactPeriod := qrmconfig.ClampNumaMemCompactCheckInterval(p.numaMemCompactCheckInterval)
	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.NumaMemCompact,
		general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		numacompact.NumaMemCompact, numaMemCompactPeriod, healthCheckTolerationTimes)
	if err != nil {
		general.Infof("setNumaMemCompact failed, err=%v", err)
	}

	// THP related handler, runs more frequently.
	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.SetMemTHP,
		general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		fragmem.SetMemTHP, 15*time.Second, healthCheckTolerationTimes)
	if err != nil {
		general.Infof("setMemTHP failed, err=%v", err)
	}

	err = periodicalhandler.RegisterPeriodicalHandlerWithHealthz(memconsts.SetHostWatermark,
		general.HealthzCheckStateNotReady, qrm.QRMMemoryPluginPeriodicalHandlerGroupName,
		hostwatermark.SetHostWatermark, 300*time.Second, healthCheckTolerationTimes)
	if err != nil {
		general.Errorf("setHostWatermark failed, err=%v", err)
	}

	go wait.Until(func() {
		periodicalhandler.ReadyToStartHandlersByGroup(qrm.QRMMemoryPluginPeriodicalHandlerGroupName)
	}, 5*time.Second, p.stopCh)

	if p.resctrlHinter != nil {
		go p.resctrlHinter.Run(p.stopCh)
	}

	if !p.enableMemoryAdvisor {
		general.Infof("start dynamic policy memory plugin without memory advisor")
		return nil
	} else if p.memoryAdvisorSocketAbsPath == "" {
		return fmt.Errorf("invalid memoryAdvisorSocketAbsPath: %s", p.memoryAdvisorSocketAbsPath)
	}

	general.Infof("start dynamic policy memory plugin with memory advisor")
	general.RegisterHeartbeatCheck(memconsts.CommunicateWithAdvisor, 2*time.Minute, general.HealthzCheckStateNotReady,
		2*time.Minute)

	err = p.initAdvisorClientConn()
	if err != nil {
		general.Errorf("initAdvisorClientConn failed with error: %v", err)
		return
	}

	p.advisorMonitor, err = timemonitor.NewTimeMonitor(memoryAdvisorHealthMonitorName, memoryAdvisorHealthMonitorInterval,
		memoryAdvisorUnhealthyThreshold, memoryAdvisorHealthyThreshold,
		util.MetricNameAdvisorUnhealthy, p.emitter, memoryAdvisorHealthyCount, true)
	if err != nil {
		general.Errorf("initialize memory advisor monitor failed with error: %v", err)
		return
	}
	go p.advisorMonitor.Run(p.stopCh)

	go wait.BackoffUntil(func() { p.serveForAdvisor(p.stopCh) }, wait.NewExponentialBackoffManager(
		800*time.Millisecond, 30*time.Second, 2*time.Minute, 2.0, 0, &clock.RealClock{}), true, p.stopCh)

	communicateWithMemoryAdvisorServer := func() {
		general.Infof("waiting memory plugin checkpoint server serving confirmation")
		if conn, err := process.Dial(p.memoryPluginSocketAbsPath, 5*time.Second); err != nil {
			general.Errorf("dial check at socket: %s failed with err: %v", p.memoryPluginSocketAbsPath, err)
			return
		} else {
			_ = conn.Close()
		}
		general.Infof("memory plugin checkpoint server serving confirmed")

		p.getAdviceFromAdvisorLoop(p.stopCh)
		select {
		case <-p.stopCh:
			// stopCh closed, no need to fall back to ListAndWatch.
			return
		default:
		}

		general.Infof("advisor does not implement GetAdvice, fall back to ListAndWatch")

		// keep compatible to old version sys advisor not supporting list containers from memory plugin
		if err := p.pushMemoryAdvisor(); err != nil {
			general.Errorf("sync existing containers to memory advisor failed with error: %v", err)
			return
		}

		// call lw of MemoryAdvisorServer and do allocation
		if err := p.lwMemoryAdvisorServer(p.stopCh); err != nil {
			general.Errorf("lwMemoryAdvisorServer failed with error: %v", err)
		} else {
			general.Infof("lwMemoryAdvisorServer finished")
		}
	}

	go wait.BackoffUntil(communicateWithMemoryAdvisorServer, wait.NewExponentialBackoffManager(800*time.Millisecond,
		30*time.Second, 2*time.Minute, 2.0, 0, &clock.RealClock{}), true, p.stopCh)

	return nil
}

func (p *DynamicPolicy) Stop() error {
	p.Lock()
	defer func() {
		// nil-safe release: oomPriorityMap is only initialized when EnableOOMPriority is true
		// and the eBPF map is successfully loaded; otherwise it remains nil.
		if p.oomPriorityMap != nil {
			p.oomPriorityMap.Close()
		}
		p.started = false
		p.Unlock()
		general.Warningf("stopped")
	}()

	if !p.started {
		general.Warningf("already stopped")
		return nil
	}
	close(p.stopCh)

	periodicalhandler.StopHandlersByGroup(qrm.QRMMemoryPluginPeriodicalHandlerGroupName)

	// close memory advisor grpc connection if it has been established (mirrors cpu DynamicPolicy.Stop).
	if p.advisorConn != nil {
		return p.advisorConn.Close()
	}

	return nil
}

func (p *DynamicPolicy) Name() string {
	return p.name
}

func (p *DynamicPolicy) ResourceName() string {
	return string(v1.ResourceMemory)
}

// GetTopologyHints returns hints of corresponding resources
func (p *DynamicPolicy) GetTopologyHints(ctx context.Context,
	req *pluginapi.ResourceRequest,
) (resp *pluginapi.ResourceHintsResponse, err error) {
	if req == nil {
		return nil, fmt.Errorf("GetTopologyHints got nil req")
	}

	// identify if the pod is a debug pod,
	// if so, apply specific strategy to it.
	// since GetKatalystQoSLevelFromResourceReq function will filter annotations,
	// we should do it before GetKatalystQoSLevelFromResourceReq.
	isDebugPod := util.IsDebugPod(req.Annotations, p.podDebugAnnoKeys)

	qosLevel, err := util.GetKatalystQoSLevelFromResourceReq(p.qosConfig, req, p.podAnnotationKeptKeys, p.podLabelKeptKeys)
	if err != nil {
		err = fmt.Errorf("GetKatalystQoSLevelFromResourceReq for pod: %s/%s, container: %s failed with error: %v",
			req.PodNamespace, req.PodName, req.ContainerName, err)
		general.Errorf("%s", err.Error())
		return nil, err
	}

	allowedResources := sets.NewString(p.ResourceName())
	allowedResources.Insert(p.extraResourceNames...)
	resourceReqInt, _, err := util.GetQuantityMapFromResourceReq(req, allowedResources)
	if err != nil {
		return nil, fmt.Errorf("getReqQuantityFromResourceReq failed with error: %v", err)
	}

	general.InfoS("called",
		"podNamespace", req.PodNamespace,
		"podName", req.PodName,
		"containerName", req.ContainerName,
		"podType", req.PodType,
		"podRole", req.PodRole,
		"containerType", req.ContainerType,
		"qosLevel", qosLevel,
		"memoryReq map(bytes)", resourceReqInt,
		"isDebugPod", isDebugPod)

	if req.ContainerType == pluginapi.ContainerType_INIT || isDebugPod {
		general.Infof("there is no NUMA preference, return nil hint")
		return util.PackResourceHintsResponse(req, string(v1.ResourceMemory),
			map[string]*pluginapi.ListOfTopologyHints{
				string(v1.ResourceMemory): nil,
			})
	}

	startTime := time.Now()
	p.RLock()
	defer func() {
		p.RUnlock()
		if err != nil {
			inplaceUpdateResizing := util.PodInplaceUpdateResizing(req)
			_ = p.emitter.StoreInt64(util.MetricNameGetTopologyHintsFailed, 1, metrics.MetricTypeNameRaw,
				metrics.MetricTag{Key: "error_message", Val: metric.MetricTagValueFormat(err)},
				metrics.MetricTag{Key: util.MetricTagNameInplaceUpdateResizing, Val: strconv.FormatBool(inplaceUpdateResizing)})
			general.ErrorS(err, "GetTopologyHints failed",
				"podNamespace", req.PodNamespace,
				"podName", req.PodName,
				"containerName", req.ContainerName,
				"inplaceUpdateResizing", inplaceUpdateResizing,
			)
		}
		general.InfoS("finished",
			"duration", time.Since(startTime),
			"podNamespace", req.PodNamespace,
			"podName", req.PodName,
			"containerName", req.ContainerName,
		)
	}()

	if p.hintHandlers[qosLevel] == nil {
		return nil, fmt.Errorf("katalyst QoS level: %s is not supported yet", qosLevel)
	}
	return p.hintHandlers[qosLevel](ctx, req)
}

// GetPodTopologyHints returns hints of corresponding resources for pod
func (p *DynamicPolicy) GetPodTopologyHints(ctx context.Context,
	req *pluginapi.PodResourceRequest,
) (*pluginapi.PodResourceHintsResponse, error) {
	return nil, util.ErrNotImplemented
}

func (p *DynamicPolicy) RemovePod(ctx context.Context,
	req *pluginapi.RemovePodRequest,
) (resp *pluginapi.RemovePodResponse, err error) {
	if req == nil {
		return nil, fmt.Errorf("RemovePod got nil req")
	}

	general.InfoS("called", "podUID", req.PodUid)

	startTime := time.Now()
	p.Lock()
	defer func() {
		p.Unlock()
		if err != nil {
			_ = p.emitter.StoreInt64(util.MetricNameRemovePodFailed, 1, metrics.MetricTypeNameRaw,
				metrics.MetricTag{Key: "error_message", Val: metric.MetricTagValueFormat(err)})
			general.ErrorS(err, "RemovePod failed", "podUID", req.PodUid)
		}
		general.InfoS("finished", "duration", time.Since(startTime), "podUID", req.PodUid)
	}()

	for lastLevelEnhancementKey, handler := range p.enhancementHandlers[apiconsts.QRMPhaseRemovePod] {
		if p.hasLastLevelEnhancementKey(lastLevelEnhancementKey, req.PodUid) {
			herr := handler(ctx, p.emitter, p.metaServer, req,
				p.state.GetPodResourceEntries())
			if herr != nil {
				return &pluginapi.RemovePodResponse{}, herr
			}
		}
	}

	if p.enableMemoryAdvisor {
		if p.advisorClient == nil {
			return nil, fmt.Errorf("memory advisor client is nil")
		}
		_, err = p.advisorClient.RemovePod(ctx, &advisorsvc.RemovePodRequest{PodUid: req.PodUid})
		if err != nil {
			return nil, fmt.Errorf("remove pod in QoS aware server failed with error: %v", err)
		}
	}

	err = p.removePod(req.PodUid, false)
	if err != nil {
		general.ErrorS(err, "remove pod failed with error", "podUID", req.PodUid)
		_ = p.emitter.StoreInt64(util.MetricNameRemovePodFailed, 1, metrics.MetricTypeNameRaw,
			metrics.MetricTag{Key: "error_message", Val: metric.MetricTagValueFormat(err)})
		return nil, err
	}

	aErr := p.adjustAllocationEntries(false)
	if aErr != nil {
		general.ErrorS(aErr, "adjustAllocationEntries failed", "podUID", req.PodUid)
	}
	if err := p.state.StoreState(); err != nil {
		general.ErrorS(err, "store state failed", "podUID", req.PodUid)
	}

	return &pluginapi.RemovePodResponse{}, nil
}

// GetResourcesAllocation returns allocation results of corresponding resources
func (p *DynamicPolicy) GetResourcesAllocation(_ context.Context,
	req *pluginapi.GetResourcesAllocationRequest,
) (*pluginapi.GetResourcesAllocationResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("GetResourcesAllocation got nil req")
	}

	p.RLock()
	defer p.RUnlock()

	podResources := make(map[string]*pluginapi.ContainerResources)
	podResourceEntries := p.state.GetPodResourceEntries()
	needUpdateMachineState := false

	for resourceName, podEntries := range podResourceEntries {
		for podUID, containerEntries := range podEntries {
			if podResources[podUID] == nil {
				podResources[podUID] = &pluginapi.ContainerResources{}
			}

			mainContainerAllocationInfo, _ := podEntries.GetMainContainerAllocation(podUID)
			for containerName, allocationInfo := range containerEntries {
				if allocationInfo == nil {
					continue
				}

				if allocationInfo.CheckSideCar() && mainContainerAllocationInfo != nil {
					if p.applySidecarAllocationInfoFromMainContainer(allocationInfo, mainContainerAllocationInfo) {
						general.Infof("pod: %s/%s sidecar container: %s update its allocation",
							allocationInfo.PodNamespace, allocationInfo.PodName, allocationInfo.ContainerName)
						if hookErr := p.updateAllocationInfo(resourceName, podUID, containerName, nil, allocationInfo, true); hookErr != nil {
							general.Errorf("updateAllocationInfo failed for pod: %s, container: %s: %v", podUID, containerName, hookErr)
						}
						needUpdateMachineState = true
					}
				}

				if podResources[podUID].ContainerResources == nil {
					podResources[podUID].ContainerResources = make(map[string]*pluginapi.ResourceAllocation)
				}

				resourceAllocation, err := podResourceEntries.GetResourceAllocation(podUID, containerName)
				if err != nil {
					errMsg := "allocationInfo.GetResourceAllocation failed"
					general.ErrorS(err, errMsg,
						"podNamespace", allocationInfo.PodNamespace,
						"podName", allocationInfo.PodName,
						"containerName", allocationInfo.ContainerName,
						"resourceName", resourceName)
					return nil, fmt.Errorf(errMsg)
				}

				if p.resctrlHinter != nil {
					p.resctrlHinter.HintResourceAllocation(allocationInfo.AllocationMeta, resourceAllocation)
				}

				podResources[podUID].ContainerResources[containerName] = resourceAllocation
			}
		}
	}

	if needUpdateMachineState {
		general.Infof("GetResourcesAllocation update machine state")
		podResourceEntries = p.state.GetPodResourceEntries()
		resourcesState, err := state.GenerateMachineStateFromPodEntries(p.state.GetMachineInfo(), p.state.GetMemoryTopology(), podResourceEntries,
			p.state.GetMachineState(), p.state.GetReservedMemory(), p.extraResourceNames)
		if err != nil {
			general.Infof("GetResourcesAllocation GenerateMachineStateFromPodEntries failed with error: %v", err)
			return nil, fmt.Errorf("calculate machineState by updated pod entries failed with error: %v", err)
		}
		p.state.SetMachineState(resourcesState, true)
	}

	return &pluginapi.GetResourcesAllocationResponse{
		PodResources: podResources,
	}, nil
}

// GetTopologyAwareResources returns allocation results of corresponding resources as topology aware format
func (p *DynamicPolicy) GetTopologyAwareResources(_ context.Context,
	req *pluginapi.GetTopologyAwareResourcesRequest,
) (*pluginapi.GetTopologyAwareResourcesResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("GetTopologyAwareResources got nil req")
	}

	p.RLock()
	defer p.RUnlock()

	resourceAllocationInfo := p.state.GetResourceAllocationInfo(req.PodUid, req.ContainerName)
	if resourceAllocationInfo == nil {
		return nil, fmt.Errorf("pod: %s, container: %s is not show up in memory plugin state", req.PodUid, req.ContainerName)
	}

	var resp *pluginapi.GetTopologyAwareResourcesResponse

	for resourceName, allocationInfo := range resourceAllocationInfo {
		topologyAwareQuantityList := util.GetTopologyAwareQuantityFromAssignmentsSize(allocationInfo.TopologyAwareAllocations)
		if resp == nil {
			resp = &pluginapi.GetTopologyAwareResourcesResponse{
				PodUid:       allocationInfo.PodUid,
				PodName:      allocationInfo.PodName,
				PodNamespace: allocationInfo.PodNamespace,
				ContainerTopologyAwareResources: &pluginapi.ContainerTopologyAwareResources{
					ContainerName:      allocationInfo.ContainerName,
					AllocatedResources: make(map[string]*pluginapi.TopologyAwareResource),
				},
			}
		}

		if allocationInfo.CheckSideCar() {
			resp.ContainerTopologyAwareResources.AllocatedResources[string(resourceName)] = &pluginapi.TopologyAwareResource{
				IsNodeResource:                    false,
				IsScalarResource:                  true,
				AggregatedQuantity:                0,
				OriginalAggregatedQuantity:        0,
				TopologyAwareQuantityList:         nil,
				OriginalTopologyAwareQuantityList: nil,
			}
		} else {
			resp.ContainerTopologyAwareResources.AllocatedResources[string(resourceName)] = &pluginapi.TopologyAwareResource{
				IsNodeResource:                    false,
				IsScalarResource:                  true,
				AggregatedQuantity:                float64(allocationInfo.AggregatedQuantity),
				OriginalAggregatedQuantity:        float64(allocationInfo.AggregatedQuantity),
				TopologyAwareQuantityList:         topologyAwareQuantityList,
				OriginalTopologyAwareQuantityList: topologyAwareQuantityList,
			}
		}
	}

	return resp, nil
}

// GetTopologyAwareAllocatableResources returns corresponding allocatable resources as topology aware format
func (p *DynamicPolicy) GetTopologyAwareAllocatableResources(context.Context,
	*pluginapi.GetTopologyAwareAllocatableResourcesRequest,
) (*pluginapi.GetTopologyAwareAllocatableResourcesResponse, error) {
	p.RLock()
	defer p.RUnlock()

	allocatableResources := make(map[string]*pluginapi.AllocatableTopologyAwareResource)

	resourceMachineState := p.state.GetMachineState()
	numaNodes := p.topology.CPUDetails.NUMANodes().ToSliceInt()

	for resourceName, machineState := range resourceMachineState {
		topologyAwareAllocatableQuantityList := make([]*pluginapi.TopologyAwareQuantity, 0, len(machineState))
		topologyAwareCapacityQuantityList := make([]*pluginapi.TopologyAwareQuantity, 0, len(machineState))

		var aggregatedAllocatableQuantity, aggregatedCapacityQuantity uint64 = 0, 0
		for _, numaNode := range numaNodes {
			numaNodeState := machineState[numaNode]
			if numaNodeState == nil {
				return nil, fmt.Errorf("nil numaNodeState for NUMA: %d", numaNode)
			}

			topologyAwareAllocatableQuantityList = append(topologyAwareAllocatableQuantityList, &pluginapi.TopologyAwareQuantity{
				ResourceValue: float64(numaNodeState.Allocatable),
				Node:          uint64(numaNode),
			})
			topologyAwareCapacityQuantityList = append(topologyAwareCapacityQuantityList, &pluginapi.TopologyAwareQuantity{
				ResourceValue: float64(numaNodeState.TotalMemSize),
				Node:          uint64(numaNode),
			})
			aggregatedAllocatableQuantity += numaNodeState.Allocatable
			aggregatedCapacityQuantity += numaNodeState.TotalMemSize
		}

		allocatableResources[string(resourceName)] = &pluginapi.AllocatableTopologyAwareResource{
			IsNodeResource:                       false,
			IsScalarResource:                     true,
			AggregatedAllocatableQuantity:        float64(aggregatedAllocatableQuantity),
			TopologyAwareAllocatableQuantityList: topologyAwareAllocatableQuantityList,
			AggregatedCapacityQuantity:           float64(aggregatedCapacityQuantity),
			TopologyAwareCapacityQuantityList:    topologyAwareCapacityQuantityList,
		}
	}

	p.addReclaimedMemoryAllocatable(allocatableResources, numaNodes, p.reclaimConsumersForKCNR)

	return &pluginapi.GetTopologyAwareAllocatableResourcesResponse{
		AllocatableResources: allocatableResources,
	}, nil
}

// addReclaimedMemoryAllocatable inserts a ReclaimedResourceMemory entry
// into allocatableResources when ReclaimConsumersForKCNR is configured.
// The reported value is (headroom * summed_percentage / 100) where
// summed_percentage is the sum of GetReclaimedPercentage across every
// configured consumer name, capped at 100 (unknown names contribute 0
// and are logged by GetReclaimedPercentage).
func (p *DynamicPolicy) addReclaimedMemoryAllocatable(
	allocatableResources map[string]*pluginapi.AllocatableTopologyAwareResource,
	numaNodes []int,
	consumerNames []string,
) {
	if !p.enableReclaimedResourceAllocatableReporting {
		return
	}

	if len(consumerNames) == 0 {
		return
	}

	numaHeadroom := p.state.GetNUMAHeadroom()
	numaHeadroomValues := make(map[int]float64, len(numaHeadroom))
	for numaNode, headroom := range numaHeadroom {
		numaHeadroomValues[numaNode] = float64(headroom)
	}
	reclaimedNUMAHeadroom := reclaim.GetReclaimedNUMAHeadroom(
		numaHeadroomValues, p.dynamicConf.GetDynamicConfiguration(), consumerNames...)

	topologyAwareList := make([]*pluginapi.TopologyAwareQuantity, 0, len(numaNodes))
	for _, numaNode := range numaNodes {
		topologyAwareList = append(topologyAwareList, &pluginapi.TopologyAwareQuantity{
			ResourceValue: reclaimedNUMAHeadroom[numaNode],
			Node:          uint64(numaNode),
		})
	}

	// Aggregate only over the topology NUMAs the caller asked about, so the
	// reported scalar matches the sum of the topology-aware list and does not
	// fold in headroom from NUMAs outside the node's CPU topology.
	var totalReclaimedHeadroom float64
	for _, numaNode := range numaNodes {
		totalReclaimedHeadroom += reclaimedNUMAHeadroom[numaNode]
	}
	aggregated := totalReclaimedHeadroom

	allocatableResources[string(apiconsts.ReclaimedResourceMemory)] = &pluginapi.AllocatableTopologyAwareResource{
		IsNodeResource:                       false,
		IsScalarResource:                     true,
		AggregatedAllocatableQuantity:        aggregated,
		TopologyAwareAllocatableQuantityList: topologyAwareList,
		AggregatedCapacityQuantity:           aggregated,
		TopologyAwareCapacityQuantityList:    topologyAwareList,
	}
}

// GetResourcePluginOptions returns options to be communicated with Resource Manager
func (p *DynamicPolicy) GetResourcePluginOptions(context.Context,
	*pluginapi.Empty,
) (*pluginapi.ResourcePluginOptions, error) {
	return &pluginapi.ResourcePluginOptions{
		PreStartRequired:      false,
		WithTopologyAlignment: true,
		NeedReconcile:         true,
		ExtraResources:        p.extraResourceNames,
	}, nil
}

// postAllocateForResctrl makes applicable changes to response's annotations
// as hint to kubelet about resctrl FS related settings
func (p *DynamicPolicy) postAllocateForResctrl(qosLevel string, req *pluginapi.ResourceRequest, resp *pluginapi.ResourceAllocationResponse) {
	if p.resctrlHinter == nil {
		return
	}
	meta := state.GenerateMemoryContainerAllocationMeta(req, qosLevel)
	p.resctrlHinter.Allocate(meta, resp.AllocationResult)
}

// Allocate is called during pod admit so that the resource
// plugin can allocate corresponding resource for the container
// according to resource request
func (p *DynamicPolicy) Allocate(ctx context.Context,
	req *pluginapi.ResourceRequest,
) (resp *pluginapi.ResourceAllocationResponse, respErr error) {
	if req == nil {
		return nil, fmt.Errorf("Allocate got nil req")
	}

	// identify if the pod is a debug pod,
	// if so, apply specific strategy to it.
	// since GetKatalystQoSLevelFromResourceReq function will filter annotations,
	// we should do it before GetKatalystQoSLevelFromResourceReq.
	isDebugPod := util.IsDebugPod(req.Annotations, p.podDebugAnnoKeys)

	existReallocAnno, isReallocation := util.IsReallocation(req.Annotations)

	qosLevel, err := util.GetKatalystQoSLevelFromResourceReq(p.qosConfig, req, p.podAnnotationKeptKeys, p.podLabelKeptKeys)
	if err != nil {
		err = fmt.Errorf("GetKatalystQoSLevelFromResourceReq for pod: %s/%s, container: %s failed with error: %v",
			req.PodNamespace, req.PodName, req.ContainerName, err)
		general.Errorf("%s", err.Error())
		return nil, err
	}

	// register post-process to inject applicable resp annotation as kubelet pod admit hint
	defer func() {
		if respErr == nil {
			p.postAllocateForResctrl(qosLevel, req, resp)
		}
	}()

	allowedResources := sets.NewString(p.ResourceName())
	allowedResources.Insert(p.extraResourceNames...)
	resourceReqInt, _, err := util.GetQuantityMapFromResourceReq(req, allowedResources)
	if err != nil {
		return nil, fmt.Errorf("getReqQuantityFromResourceReq failed with error: %v", err)
	}

	general.InfoS("called",
		"podNamespace", req.PodNamespace,
		"podName", req.PodName,
		"containerName", req.ContainerName,
		"podType", req.PodType,
		"podRole", req.PodRole,
		"qosLevel", qosLevel,
		"memoryReq map(bytes)", resourceReqInt,
		"hint", req.Hint)

	if req.ContainerType == pluginapi.ContainerType_INIT {
		return &pluginapi.ResourceAllocationResponse{
			PodUid:         req.PodUid,
			PodNamespace:   req.PodNamespace,
			PodName:        req.PodName,
			ContainerName:  req.ContainerName,
			ContainerType:  req.ContainerType,
			ContainerIndex: req.ContainerIndex,
			PodRole:        req.PodRole,
			PodType:        req.PodType,
			ResourceName:   string(v1.ResourceMemory),
			Labels:         general.DeepCopyMap(req.Labels),
			Annotations:    general.DeepCopyMap(req.Annotations),
		}, nil
	} else if isDebugPod {
		return &pluginapi.ResourceAllocationResponse{
			PodUid:         req.PodUid,
			PodNamespace:   req.PodNamespace,
			PodName:        req.PodName,
			ContainerName:  req.ContainerName,
			ContainerType:  req.ContainerType,
			ContainerIndex: req.ContainerIndex,
			PodRole:        req.PodRole,
			PodType:        req.PodType,
			ResourceName:   string(v1.ResourceMemory),
			AllocationResult: &pluginapi.ResourceAllocation{
				ResourceAllocation: map[string]*pluginapi.ResourceAllocationInfo{
					string(v1.ResourceMemory): {
						// return ResourceAllocation with empty OciPropertyName, AllocatedQuantity, AllocationResult for containers in debug pod,
						// it won't influence oci spec properties of the container
						IsNodeResource:   false,
						IsScalarResource: true,
					},
				},
			},
			Labels:      general.DeepCopyMap(req.Labels),
			Annotations: general.DeepCopyMap(req.Annotations),
		}, nil
	}

	startTime := time.Now()
	p.Lock()
	defer func() {
		// calls sys-advisor to inform the latest container
		// currently, sys-advisor only supports v1.ResourceMemory, and hugepages is not supported
		if p.enableMemoryAdvisor && respErr == nil && req.ContainerType != pluginapi.ContainerType_INIT {
			_, err := p.advisorClient.AddContainer(ctx, &advisorsvc.ContainerMetadata{
				PodUid:          req.PodUid,
				PodNamespace:    req.PodNamespace,
				PodName:         req.PodName,
				ContainerName:   req.ContainerName,
				ContainerType:   req.ContainerType,
				ContainerIndex:  req.ContainerIndex,
				Labels:          maputil.CopySS(req.Labels),
				Annotations:     maputil.CopySS(req.Annotations),
				QosLevel:        qosLevel,
				RequestQuantity: uint64(resourceReqInt[v1.ResourceMemory]),
			})
			if err != nil {
				resp = nil
				respErr = fmt.Errorf("add container to qos aware server failed with error: %v", err)
				_ = p.removeContainer(req.PodUid, req.ContainerName, false)
			}
		} else if respErr != nil {
			inplaceUpdateResizing := util.PodInplaceUpdateResizing(req)
			if !inplaceUpdateResizing {
				_ = p.removeContainer(req.PodUid, req.ContainerName, false)
			}

			metricTags := []metrics.MetricTag{
				{Key: "error_message", Val: metric.MetricTagValueFormat(respErr)},
				{Key: util.MetricTagNameInplaceUpdateResizing, Val: strconv.FormatBool(inplaceUpdateResizing)},
			}
			if existReallocAnno {
				metricTags = append(metricTags, metrics.MetricTag{Key: "reallocation", Val: isReallocation})
			}
			_ = p.emitter.StoreInt64(util.MetricNameAllocateFailed, 1, metrics.MetricTypeNameRaw, metricTags...)
		}
		if err := p.state.StoreState(); err != nil {
			general.ErrorS(err, "store state failed", "podName", req.PodName, "containerName", req.ContainerName)
		}

		p.Unlock()
		if respErr != nil {
			general.ErrorS(respErr, "Allocate failed",
				"podNamespace", req.PodNamespace,
				"podName", req.PodName,
				"containerName", req.ContainerName,
			)
		}
		general.InfoS("finished",
			"duration", time.Since(startTime),
			"podNamespace", req.PodNamespace,
			"podName", req.PodName,
			"containerName", req.ContainerName,
		)
		return
	}()

	resourceAllocationInfo := p.state.GetResourceAllocationInfo(req.PodUid, req.ContainerName)
	// The length of all current allocation for every resource should be the same as the length of requested resources.
	if len(resourceAllocationInfo) > 0 && len(resourceAllocationInfo) != len(resourceReqInt) {
		general.ErrorS(fmt.Errorf("number of existing allocated resources: %d does not match number of resource requests: %d",
			len(resourceAllocationInfo), len(resourceReqInt)),
			"allocation error",
			"podNamespace", req.PodNamespace,
			"podName", req.PodName,
			"containerName", req.ContainerName)
		return nil, fmt.Errorf("number of existing allocated resources: %d does not match number of resource requests: %d",
			len(resourceAllocationInfo), len(resourceReqInt))
	}

	for resName, allocationInfo := range resourceAllocationInfo {
		reqInt, ok := resourceReqInt[resName]
		if !ok {
			general.ErrorS(fmt.Errorf("unable to find request quantity for resource that is already allocated"),
				"allocation error",
				"podNamespace", req.PodNamespace,
				"podName", req.PodName,
				"containerName", req.ContainerName,
				"resourceName", resName)
			return nil, fmt.Errorf("unable to find request quantity for resource that is already allocated")
		}

		if allocationInfo != nil && allocationInfo.AggregatedQuantity >= uint64(reqInt) && !util.PodInplaceUpdateResizing(req) {
			general.InfoS("already allocated and meet requirement",
				"podNamespace", req.PodNamespace,
				"podName", req.PodName,
				"containerName", req.ContainerName,
				"memoryReq(bytes)", resourceReqInt,
				"currentResult(bytes)", allocationInfo.AggregatedQuantity)
		}
	}

	if p.allocationHandlers[qosLevel] == nil {
		return nil, fmt.Errorf("katalyst QoS level: %s is not supported yet", qosLevel)
	}
	return p.allocationHandlers[qosLevel](ctx, req, false)
}

// AllocateForPod is called during pod admit so that the resource
// plugin can allocate corresponding resource for the pod
// according to resource request
func (p *DynamicPolicy) AllocateForPod(ctx context.Context,
	req *pluginapi.PodResourceRequest,
) (resp *pluginapi.PodResourceAllocationResponse, respErr error) {
	return nil, util.ErrNotImplemented
}

// PreStartContainer is called, if indicated by resource plugin during registration phase,
// before each container start. Resource plugin can run resource specific operations
// such as resetting the resource before making resources available to the container
func (p *DynamicPolicy) PreStartContainer(context.Context, *pluginapi.PreStartContainerRequest) (*pluginapi.PreStartContainerResponse, error) {
	return nil, nil
}

func (p *DynamicPolicy) removePod(podUID string, persistCheckpoint bool) error {
	podResourceEntries := p.state.GetPodResourceEntries()
	for _, podEntries := range podResourceEntries {
		delete(podEntries, podUID)
	}

	resourcesMachineState, err := state.GenerateMachineStateFromPodEntries(p.state.GetMachineInfo(), p.state.GetMemoryTopology(), podResourceEntries,
		p.state.GetMachineState(), p.state.GetReservedMemory(), p.extraResourceNames)
	if err != nil {
		general.Errorf("pod: %s, GenerateMachineStateFromPodEntries failed with error: %v", podUID, err)
		return fmt.Errorf("calculate machineState by updated pod entries failed with error: %v", err)
	}

	p.state.SetPodResourceEntries(podResourceEntries, false)
	p.state.SetMachineState(resourcesMachineState, false)
	if persistCheckpoint {
		return p.state.StoreState()
	}
	return nil
}

func (p *DynamicPolicy) removeContainer(podUID, containerName string, persistCheckpoint bool) error {
	podResourceEntries := p.state.GetPodResourceEntries()

	found := false
	for _, podEntries := range podResourceEntries {
		if podEntries[podUID][containerName] != nil {
			found = true
		}

		delete(podEntries[podUID], containerName)
	}

	if !found {
		return nil
	}

	resourcesMachineState, err := state.GenerateMachineStateFromPodEntries(p.state.GetMachineInfo(), p.state.GetMemoryTopology(), podResourceEntries,
		p.state.GetMachineState(), p.state.GetReservedMemory(), p.extraResourceNames)
	if err != nil {
		general.Errorf("pod: %s, container: %s GenerateMachineStateFromPodEntries failed with error: %v", podUID, containerName, err)
		return fmt.Errorf("calculate machineState by updated pod entries failed with error: %v", err)
	}

	p.state.SetPodResourceEntries(podResourceEntries, false)
	p.state.SetMachineState(resourcesMachineState, false)
	if persistCheckpoint {
		return p.state.StoreState()
	}
	return nil
}

// getContainerRequestedMemoryBytes parses and returns requested memory bytes for the given container
func (p *DynamicPolicy) getContainerRequestedMemoryBytes(allocationInfo *state.AllocationInfo) uint64 {
	if allocationInfo == nil {
		general.Errorf("got nil allocationInfo")
		return 0
	}

	if p.metaServer == nil {
		general.Errorf("got nil metaServer, return the origin value")
		return allocationInfo.AggregatedQuantity
	}

	// TODO optimize this logic someday:
	//	only for refresh cpu request for old pod with cpu ceil and old VPA pods.
	//  we can remove refresh logic after upgrade all kubelet and qrm.
	if allocationInfo.CheckShared() {
		// if there is these two annotations in memory state, it is a new pod,
		// we don't need to check the pod request from podWatcher
		if allocationInfo.Annotations[apiconsts.PodAnnotationAggregatedRequestsKey] != "" ||
			allocationInfo.Annotations[apiconsts.PodAnnotationInplaceUpdateResizingKey] != "" {
			return allocationInfo.AggregatedQuantity
		}

		if allocationInfo.CheckNUMABinding() {
			// snb count all memory into main container, sidecar is zero
			if allocationInfo.CheckSideCar() {
				// sidecar container always is zero
				general.Infof("[snb] get memory request quantity: (%d -> 0) for pod: %s/%s container(sidecar): %s",
					allocationInfo.AggregatedQuantity, allocationInfo.PodNamespace, allocationInfo.PodName, allocationInfo.ContainerName)
				return 0
			} else {
				// main container contains the whole pod request (both sidecars and main container).
				// check pod memory aggregated quantity from podWatcher
				podAggregatedMemoryRequestBytes, err := p.getPodSpecAggregatedMemoryRequestBytes(allocationInfo.PodUid)
				if err != nil {
					general.Errorf("[snb] get container failed with error: %v, return the origin value", err)
					return allocationInfo.AggregatedQuantity
				}

				// only handle scale in case
				if podAggregatedMemoryRequestBytes < allocationInfo.AggregatedQuantity {
					general.Infof("[snb] get memory request quantity: (%d->%d) for pod: %s/%s container: %s from podWatcher",
						allocationInfo.AggregatedQuantity, podAggregatedMemoryRequestBytes, allocationInfo.PodNamespace, allocationInfo.PodName, allocationInfo.ContainerName)
					return podAggregatedMemoryRequestBytes
				}
			}
		} else {
			// non-binding share cores pod
			requestBytes, err := p.getContainerSpecMemoryRequestBytes(allocationInfo.PodUid, allocationInfo.ContainerName)
			if err != nil {
				general.Errorf("[other] get container failed with error: %v, return the origin value", err)
				return allocationInfo.AggregatedQuantity
			}
			if requestBytes != allocationInfo.AggregatedQuantity {
				general.Infof("[share] get memory request quantity: (%d->%d) for pod: %s/%s container: %s from podWatcher",
					allocationInfo.AggregatedQuantity, requestBytes, allocationInfo.PodNamespace, allocationInfo.PodName, allocationInfo.ContainerName)
				return requestBytes
			}
		}
	}

	general.Infof("get memory request bytes: %d for pod: %s/%s container: %s from podWatcher",
		allocationInfo.AggregatedQuantity, allocationInfo.PodNamespace, allocationInfo.PodName, allocationInfo.ContainerName)
	return allocationInfo.AggregatedQuantity
}

func (p *DynamicPolicy) getPodSpecAggregatedMemoryRequestBytes(podUID string) (uint64, error) {
	pod, err := p.metaServer.GetPod(context.Background(), podUID)
	if err != nil {
		general.Errorf("get pod failed with error: %v", err)
		return 0, err
	} else if pod == nil {
		general.Errorf("get pod failed with not found")
		return 0, errors.New("pod not found")
	}

	requestBytes := uint64(0)
	for _, container := range pod.Spec.Containers {
		containerMemoryQuantity := native.MemoryQuantityGetter()(container.Resources.Requests)
		requestBytes += uint64(general.Max(int(containerMemoryQuantity.Value()), 0))
	}

	return requestBytes, nil
}

func (p *DynamicPolicy) getContainerSpecMemoryRequestBytes(podUID, containerName string) (uint64, error) {
	container, err := p.metaServer.GetContainerSpec(podUID, containerName)
	if err != nil {
		general.Errorf("get container failed with error: %v", err)
		return 0, err
	} else if container == nil {
		general.Errorf("get container failed with not found")
		return 0, errors.New("container not found")
	}

	memoryQuantity := native.MemoryQuantityGetter()(container.Resources.Requests)
	requestBytes := uint64(general.Max(int(memoryQuantity.Value()), 0))

	return requestBytes, nil
}

// hasLastLevelEnhancementKey check if the pod with the given UID has the corresponding last level enhancement key
func (p *DynamicPolicy) hasLastLevelEnhancementKey(lastLevelEnhancementKey string, podUID string) bool {
	podEntries := p.state.GetPodResourceEntries()[v1.ResourceMemory]

	for _, allocationInfo := range podEntries[podUID] {
		if _, ok := allocationInfo.Annotations[lastLevelEnhancementKey]; ok {
			general.Infof("pod: %s has last level enhancement key: %s", podUID, lastLevelEnhancementKey)
			return true
		}
	}

	general.Infof("pod: %s does not have last level enhancement key: %s", podUID, lastLevelEnhancementKey)
	return false
}

func (p *DynamicPolicy) checkNonBindingShareCoresMemoryResource(req *pluginapi.ResourceRequest) (bool, error) {
	reqInt, _, err := util.GetPodAggregatedRequestResource(req)
	if err != nil {
		return false, fmt.Errorf("GetQuantityMapFromResourceReq failed with error: %v", err)
	}

	shareCoresAllocated := uint64(reqInt)
	podEntries := p.state.GetPodResourceEntries()[v1.ResourceMemory]
	for podUid, containerEntries := range podEntries {
		for _, containerAllocation := range containerEntries {
			// skip the current pod
			if podUid == req.PodUid {
				continue
			}
			// shareCoresAllocated should involve both main and sidecar containers
			// for shared-qos pods that are not numa-bound (i.e. consume the
			// non-binding share-cores memory pool).
			if containerAllocation.CheckShared() && !containerAllocation.CheckNUMABinding() {
				shareCoresAllocated += p.getContainerRequestedMemoryBytes(containerAllocation)
			}
		}
	}

	machineState := p.state.GetMachineState()
	resourceState := machineState[v1.ResourceMemory]
	numaWithoutNUMABindingPods := resourceState.GetNUMANodesWithoutSharedOrDedicatedNUMABindingPods()
	numaAllocatableWithoutNUMABindingPods := uint64(0)
	for _, numaID := range numaWithoutNUMABindingPods.ToSliceInt() {
		numaAllocatableWithoutNUMABindingPods += resourceState[numaID].Allocatable
	}

	general.Infof("[checkNonBindingShareCoresMemoryResource] node memory allocated: %d, allocatable: %d", shareCoresAllocated, numaAllocatableWithoutNUMABindingPods)
	if shareCoresAllocated > numaAllocatableWithoutNUMABindingPods {
		general.Warningf("[checkNonBindingShareCoresMemoryResource] no enough memory resource for non-binding share cores pod: %s/%s, container: %s (allocated: %d, allocatable: %d)",
			req.PodNamespace, req.PodName, req.ContainerName, shareCoresAllocated, numaAllocatableWithoutNUMABindingPods)
		return false, nil
	}

	general.InfoS("checkNonBindingShareCoresMemoryResource memory successfully",
		"podNamespace", req.PodNamespace,
		"podName", req.PodName,
		"containerName", req.ContainerName,
		"reqInt", reqInt)

	return true, nil
}

// RegisterAllocationHook registers a hook that is called before allocation info is updated.
// Currently only supports one hook per policy, but we maintain a list for future extension.
func (p *DynamicPolicy) RegisterAllocationHook(hook AllocationHook) {
	p.Lock()
	defer p.Unlock()
	p.allocationHooks = append(p.allocationHooks, hook)
}

// invokeAllocationHooks triggers all registered allocation hooks.
// Note: This method must be called with the lock held by the caller if concurrency protection is needed.
// We avoid internal locking here to prevent potential deadlocks when called from methods that already hold the lock.
func (p *DynamicPolicy) invokeAllocationHooks(resourceName v1.ResourceName, oldInfo, newInfo *state.AllocationInfo) error {
	for _, hook := range p.allocationHooks {
		if err := hook(resourceName, oldInfo, newInfo); err != nil {
			return err
		}
	}

	return nil
}

// invokeAllocationHooksForPodResourceEntries triggers allocation hooks for non-pool containers across all resources.
// Note: This method must be called with the lock held by the caller to ensure state consistency
// and avoid deadlocks due to nested locking.
func (p *DynamicPolicy) invokeAllocationHooksForPodResourceEntries(curPodResourceEntries, newPodResourceEntries state.PodResourceEntries) error {
	if len(p.allocationHooks) == 0 {
		return nil
	}

	for resourceName, newPodEntries := range newPodResourceEntries {
		for podUID, containerEntries := range newPodEntries {
			for containerName, newAllocationInfo := range containerEntries {
				var oldAllocationInfo *state.AllocationInfo
				if curPodEntries, ok := curPodResourceEntries[resourceName]; ok {
					if curContainerEntries, ok := curPodEntries[podUID]; ok {
						oldAllocationInfo = curContainerEntries[containerName]
					}
				}
				if err := p.invokeAllocationHooks(resourceName, oldAllocationInfo, newAllocationInfo); err != nil {
					return fmt.Errorf("invokeAllocationHooks failed for resource: %s, pod: %s, container: %s: %v",
						resourceName, podUID, containerName, err)
				}
			}
		}
	}
	return nil
}

// updateAllocationInfo wraps state.SetAllocationInfo with hook execution.
// If no hooks are registered, it avoids the overhead of retrieving the old allocation info.
func (p *DynamicPolicy) updateAllocationInfo(resourceName v1.ResourceName, podUID, containerName string, oldAllocationInfo, allocationInfo *state.AllocationInfo, persist bool) error {
	if len(p.allocationHooks) > 0 {
		if oldAllocationInfo == nil {
			oldAllocationInfo = p.state.GetAllocationInfo(resourceName, podUID, containerName)
		}
		if err := p.invokeAllocationHooks(resourceName, oldAllocationInfo, allocationInfo); err != nil {
			return err
		}
	}

	p.state.SetAllocationInfo(resourceName, podUID, containerName, allocationInfo, persist)
	return nil
}

// topologyAllocationHook is the default hook that injects topology allocation annotations
// into the allocation info when the topology allocation changes.
func (p *DynamicPolicy) topologyAllocationHook(resourceName v1.ResourceName, oldInfo, newInfo *state.AllocationInfo) error {
	if newInfo == nil || !newInfo.CheckMainContainer() || !newInfo.CheckNUMABinding() {
		return nil
	}

	if !IsTopologyAllocationChanged(oldInfo, newInfo) {
		return nil
	}

	if newInfo.CheckReclaimedActualNUMABinding() {
		if newInfo.Annotations == nil {
			newInfo.Annotations = make(map[string]string)
		}
		newInfo.Annotations[p.numaBindResultResourceAllocationAnnotationKey] = newInfo.NumaAllocationResult.String()
	}

	annotations := getMemoryTopologyAllocationsAnnotationsByAllocationInfo(resourceName, newInfo, p.topologyAllocationAnnotationKey)
	if annotations != nil {
		newInfo.Annotations = general.MergeAnnotations(newInfo.Annotations, annotations)
	}

	return nil
}
