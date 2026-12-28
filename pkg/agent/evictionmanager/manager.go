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

// Package evictionmanager is the package that contains the libraries that drive the Kubelet binary.
// The kubelet is responsible for node level pod management.  It runs on each worker in the cluster.
package evictionmanager // import "github.com/kubewharf/katalyst-core/pkg/evictionmanager"

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	//nolint
	"github.com/golang/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"k8s.io/kubernetes/pkg/apis/core/v1/helper/qos"
	clocks "k8s.io/utils/clock"

	"github.com/kubewharf/katalyst-api/pkg/apis/node/v1alpha1"
	apiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-api/pkg/plugins/registration"
	pluginapi "github.com/kubewharf/katalyst-api/pkg/protocol/evictionplugin/v1alpha1"
	endpointpkg "github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/endpoint"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin/cpu"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin/memory"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin/network"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin/resource"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/plugin/rootfs"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/podkiller"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/podnotifier"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/record"
	"github.com/kubewharf/katalyst-core/pkg/agent/evictionmanager/rule"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/client/control"
	pkgconfig "github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/credential"
	"github.com/kubewharf/katalyst-core/pkg/util/credential/authorization"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

const (
	MetricsNameVictimPodCNT           = "victims_cnt"
	MetricsNameRunningPodCNT          = "running_pod_cnt"
	MetricsNameCandidatePodCNT        = "candidate_pod_cnt"
	MetricsNameDryRunVictimPodCNT     = "dryrun_victims_cnt"
	MetricsNameRequestConditionCNT    = "request_condition_cnt"
	MetricsNameEvictionPluginCalled   = "eviction_plugin_called"
	MetricsNameEvictionPluginValidate = "eviction_plugin_validate"

	MetricsNameGetEvictionRecordCost   = "get_eviction_record_cost"
	MetricsNameGetEvictionRecordFailed = "get_eviction_record_failed"

	ValidateFailedReasonGetTokenFailed     = "get_token_failed"
	ValidateFailedReasonAuthenticateFailed = "authenticate_failed"
	ValidateFailedReasonNoPermission       = "no_permission"

	UserUnknown = "unknown"

	MetricsPodLabelPrefix      = "pod"
	MetricsPodAnnotationPrefix = "pod_anno"
	metricsTagKeyNativeQoS     = "native_qos"

	evictionManagerHealthCheckName = "eviction_manager_sync"
	reportTaintHealthCheckName     = "eviction_manager_report_taint"
	reportCNRTaintHealthCheckName  = "eviction_manager_report_cnr_taint"
	syncTolerationTurns            = 3
	reportTaintToleration          = 15 * time.Second

	cnrTaintReporterPluginName = "cnr-taint-reporter"
)

// LatestCNRGetter returns the latest CNR resources.
type LatestCNRGetter func() *v1alpha1.CustomNodeResource

// LatestPodsGetter returns the latest pods that are running.
type LatestPodsGetter func() []*v1.Pod

// EvictionManger reconciles to check if some threshold has been met, and
// trigger pod eviction actions if needed.
type EvictionManger struct {
	conf          *pkgconfig.Configuration
	genericClient *client.GenericClientSet

	endpointLock   sync.RWMutex
	conditionLock  sync.RWMutex
	collectionLock sync.Mutex

	// clock is an interface that provides time related functionality in a way that makes it
	// easy to test the code.
	clock clocks.WithTickerAndDelayedExecution

	podNotifier podnotifier.PodNotifier
	podKiller   podkiller.PodKiller

	killQueue    rule.EvictionQueue
	killStrategy rule.EvictionStrategy

	// metaGetter is used to collect metadata universal metaServer.
	metaGetter *metaserver.MetaServer
	// emitter is used to emit metrics.
	emitter metrics.MetricEmitter

	// endpoints cache registered eviction plugin endpoints.
	endpoints map[string]endpointpkg.Endpoint
	// conditions map condition name to *pluginapi.Condition, and they will be reported to node or CNR.
	conditions map[string]*pluginapi.Condition

	// conditionsLastObservedAt map condition name to *pluginapi.Condition with latest observed timestamp.
	conditionsLastObservedAt map[string]conditionObservedAt
	// thresholdsFirstObservedAt map eviction plugin name to *pluginapi.Condition with firstly observed timestamp.
	thresholdsFirstObservedAt map[string]thresholdObservedAt

	cnrTaintReporter control.Reporter

	cred credential.Credential
	auth authorization.AccessControl

	recordManager record.EvictionRecordManager
}

var InnerEvictionPluginsDisabledByDefault = sets.NewString()

func NewInnerEvictionPluginInitializers() map[string]plugin.InitFunc {
	innerEvictionPluginInitializers := make(map[string]plugin.InitFunc)
	innerEvictionPluginInitializers[resource.ReclaimedResourcesEvictionPluginName] = resource.NewReclaimedResourcesEvictionPlugin
	innerEvictionPluginInitializers[resource.ReclaimedNumaResourcesEvictionPluginName] = resource.NewReclaimedNumaResourcesEvictionPlugin
	innerEvictionPluginInitializers[memory.EvictionPluginNameNumaMemoryPressure] = memory.NewNumaMemoryPressureEvictionPlugin
	innerEvictionPluginInitializers[memory.EvictionPluginNameSystemMemoryPressure] = memory.NewSystemPressureEvictionPlugin
	innerEvictionPluginInitializers[memory.EvictionPluginNameRssOveruse] = memory.NewRssOveruseEvictionPlugin
	innerEvictionPluginInitializers[rootfs.EvictionPluginNamePodRootfsPressure] = rootfs.NewPodRootfsPressureEvictionPlugin
	innerEvictionPluginInitializers[network.EvictionPluginNameNetwork] = network.NewNICEvictionPlugin
	innerEvictionPluginInitializers[rootfs.EvictionPluginNamePodRootfsOveruse] = rootfs.NewPodRootfsOveruseEvictionPlugin
	innerEvictionPluginInitializers[cpu.EvictionPluginNameSystemCPUPressure] = cpu.NewCPUSystemPressureEvictionPlugin
	return innerEvictionPluginInitializers
}

// initializeKiller initializes a single killer instance
func initializeKiller(killerType string, initializer podkiller.InitFunc, conf *pkgconfig.Configuration,
	kubeClient kubernetes.Interface, recorder events.EventRecorder, emitter metrics.MetricEmitter,
) (podkiller.Killer, error) {
	killer, err := initializer(conf, kubeClient, recorder, emitter)
	if err != nil {
		return nil, fmt.Errorf("failed to init killer %v: %v", killerType, err)
	}
	return killer, nil
}

func initializeRuleBasedKiller(
	initializers map[string]podkiller.InitFunc,
	ruleInitializers map[string]podkiller.RuleInitFunc,
	conf *pkgconfig.Configuration,
	kubeClient kubernetes.Interface,
	recorder events.EventRecorder,
	emitter metrics.MetricEmitter,
) (podkiller.Killer, error) {
	initializer, ok := initializers[conf.PodKiller]
	if !ok {
		return nil, fmt.Errorf("unsupported pod killer %v", conf.PodKiller)
	}

	defaultKiller, err := initializeKiller(conf.PodKiller, initializer, conf,
		kubeClient, recorder, emitter)
	if err != nil {
		return nil, err
	}

	killerCache := map[string]podkiller.Killer{
		conf.PodKiller: defaultKiller,
	}
	factory := func(killerName string) (podkiller.Killer, error) {
		if killer, ok := killerCache[killerName]; ok {
			return killer, nil
		}
		initializer, ok := initializers[killerName]
		if !ok {
			return nil, fmt.Errorf("unsupported pod killer %v", killerName)
		}

		killer, err := initializeKiller(killerName, initializer, conf, kubeClient, recorder, emitter)
		if err != nil {
			return nil, err
		}
		killerCache[killerName] = killer
		return killer, nil
	}

	ruleNames := make([]string, 0, len(ruleInitializers))
	for ruleName := range ruleInitializers {
		ruleNames = append(ruleNames, ruleName)
	}
	sort.Strings(ruleNames)

	rules := make([]podkiller.KillerRule, 0, len(ruleNames))
	for _, ruleName := range ruleNames {
		initRule, ok := ruleInitializers[ruleName]
		if !ok {
			return nil, fmt.Errorf("unsupported pod killer rule %v", ruleName)
		}
		if initRule == nil {
			return nil, fmt.Errorf("killer rule initializer %q must not be nil", ruleName)
		}
		rule, err := initRule(conf, factory)
		if err != nil {
			return nil, fmt.Errorf("failed to init killer rule %v: %v", ruleName, err)
		}
		if rule == nil {
			return nil, fmt.Errorf("killer rule %q must not be nil", ruleName)
		}
		rules = append(rules, rule)
	}

	return podkiller.NewRuleBasedKiller(defaultKiller, rules)
}

func NewEvictionManager(genericClient *client.GenericClientSet, recorder events.EventRecorder,
	metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter, conf *pkgconfig.Configuration,
) (*EvictionManger, error) {
	queue := rule.NewFIFOEvictionQueue(conf.EvictionBurst)

	killer, err := initializeRuleBasedKiller(podkiller.GetRegisteredKillerInitializers(), podkiller.GetRegisteredKillerRuleInitializers(),
		conf, genericClient.KubeClient, recorder, emitter)
	if err != nil {
		return nil, fmt.Errorf("failed to init rule-based killer: %v", err)
	}

	podKiller := podkiller.NewAsynchronizedPodKiller(killer, metaServer.PodFetcher, genericClient.KubeClient)

	notifier, err := podnotifier.NewHostPathPodNotifier(conf, genericClient.KubeClient, metaServer, recorder, emitter)
	if err != nil {
		return nil, fmt.Errorf("failed to create pod notifier: %v", err)
	}
	podNotifier := podnotifier.NewSynchronizedPodNotifier(notifier)

	cnrTaintReporter, err := control.NewGenericReporterPlugin(cnrTaintReporterPluginName, conf, emitter)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize cnr taint reporter plugin: %v", err)
	}

	var recordManager record.EvictionRecordManager
	if conf.RecordManager != "" {
		recordManager, err = record.GetEvictionRecordManager(conf.RecordManager, record.InitOptions{
			Conf:       conf,
			MetaServer: metaServer,
			Emitter:    emitter,
			ClientSet:  genericClient,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to initialize record manager %s: %v", conf.RecordManager, err)
		}
		general.Infof("initialize record manager %s success", conf.RecordManager)
	} else {
		recordManager = &record.DummyEvictionRecordManager{}
	}

	e := &EvictionManger{
		killQueue:    queue,
		killStrategy: rule.NewEvictionStrategyImpl(conf),

		metaGetter:                metaServer,
		emitter:                   emitter,
		podKiller:                 podKiller,
		podNotifier:               podNotifier,
		cnrTaintReporter:          cnrTaintReporter,
		endpoints:                 make(map[string]endpointpkg.Endpoint),
		conf:                      conf,
		conditions:                make(map[string]*pluginapi.Condition),
		conditionsLastObservedAt:  make(map[string]conditionObservedAt),
		thresholdsFirstObservedAt: make(map[string]thresholdObservedAt),
		clock:                     clocks.RealClock{},
		genericClient:             genericClient,
		cred:                      credential.DefaultCredential(),
		auth:                      authorization.DefaultAccessControl(),
		recordManager:             recordManager,
	}

	cred, credErr := credential.GetCredential(conf.GenericConfiguration, conf.DynamicAgentConfiguration)
	if credErr != nil {
		return nil, credErr
	}
	e.cred = cred

	accessControl, acErr := authorization.GetAccessControl(conf.GenericConfiguration, conf.DynamicAgentConfiguration)
	if acErr != nil {
		return nil, acErr
	}
	e.auth = accessControl

	e.getEvictionPlugins(genericClient, recorder, metaServer, emitter, conf, NewInnerEvictionPluginInitializers())
	return e, nil
}

func (m *EvictionManger) getEvictionPlugins(genericClient *client.GenericClientSet, recorder events.EventRecorder, metaServer *metaserver.MetaServer,
	emitter metrics.MetricEmitter, conf *pkgconfig.Configuration, innerEvictionPluginInitializers map[string]plugin.InitFunc,
) {
	m.endpointLock.Lock()
	for pluginName, initFn := range innerEvictionPluginInitializers {
		if !general.IsNameEnabled(pluginName, InnerEvictionPluginsDisabledByDefault, conf.GenericEvictionConfiguration.InnerPlugins) {
			general.Warningf(" %s is disabled", pluginName)
			continue
		}

		curPlugin := initFn(genericClient, recorder, metaServer, emitter, conf)
		m.endpoints[curPlugin.Name()] = curPlugin
	}
	m.endpointLock.Unlock()
}

func (m *EvictionManger) Run(ctx context.Context) {
	general.Infof(" run with podKiller %v", m.podKiller.Name())
	defer general.Infof(" started")
	general.RegisterHeartbeatCheck(evictionManagerHealthCheckName, syncTolerationTurns*m.conf.EvictionManagerSyncPeriod,
		general.HealthzCheckStateNotReady, syncTolerationTurns*m.conf.EvictionManagerSyncPeriod)
	general.RegisterHeartbeatCheck(reportTaintHealthCheckName, reportTaintToleration,
		general.HealthzCheckStateNotReady, reportTaintToleration)
	general.RegisterHeartbeatCheck(reportCNRTaintHealthCheckName, reportTaintToleration,
		general.HealthzCheckStateNotReady, reportTaintToleration)
	m.podKiller.Start(ctx)
	m.podNotifier.Start(ctx)
	for _, endpoint := range m.endpoints {
		endpoint.Start()
	}
	m.cred.Run(ctx)
	m.auth.Run(ctx)
	go m.recordManager.Run(ctx)
	go func() {
		err := m.cnrTaintReporter.Run(ctx)
		if err != nil {
			general.Fatalf("cnr taint reporter failed with error: %v", err)
		}
	}()
	go wait.UntilWithContext(ctx, m.sync, m.conf.EvictionManagerSyncPeriod)
	go wait.UntilWithContext(ctx, m.reportConditionsAsNodeTaints, time.Second*5)
	go wait.UntilWithContext(ctx, m.reportConditionsAsCNRTaints, time.Second*5)
	<-ctx.Done()
}

func (m *EvictionManger) sync(ctx context.Context) {
	var err error
	defer func() {
		_ = general.UpdateHealthzStateByError(evictionManagerHealthCheckName, err)
	}()

	activePods, err := m.metaGetter.GetPodList(ctx, native.PodIsActive)
	if err != nil {
		general.Errorf("failed to list pods from metaServer: %v", err)
		return
	}

	general.Infof(" currently, there are %v active pods", len(activePods))
	_ = m.emitter.StoreInt64(MetricsNameRunningPodCNT, int64(len(activePods)), metrics.MetricTypeNameRaw)

	pods := m.filterEvictionCandidates(activePods)
	general.Infof(" currently, there are %v candidate pods", len(pods))
	_ = m.emitter.StoreInt64(MetricsNameCandidatePodCNT, int64(len(pods)), metrics.MetricTypeNameRaw)

	collector, collectErr := m.collectEvictionResult(ctx, pods)
	if collectErr != nil {
		general.Infof("collect eviction result error:%v", collectErr)
	}

	errList := make([]error, 0)
	notifyErr := m.doNotify(collector.getSoftEvictPods())
	if notifyErr != nil {
		errList = append(errList, notifyErr)
	}

	evictErr := m.doEvict(collector.getSoftEvictPods(), collector.getForceEvictPods())
	if evictErr != nil {
		errList = append(errList, evictErr)
	}
	if len(errList) > 0 {
		err = errors.NewAggregate(errList)
	}
}

func (m *EvictionManger) filterEvictionCandidates(pods []*v1.Pod) []*v1.Pod {
	pods = native.FilterOutSkipEvictionPods(pods, m.conf.EvictionSkippedAnnotationKeys, m.conf.EvictionSkippedLabelKeys)
	return m.killStrategy.FilterPods(pods)
}

func (m *EvictionManger) collectEvictionResult(ctx context.Context, pods []*v1.Pod) (*evictionRespCollector, error) {
	// Only one collection owns a round; endpoint lifecycle never waits on RPCs.
	m.collectionLock.Lock()
	defer m.collectionLock.Unlock()
	dynamicConfig := m.conf.GetDynamicConfiguration()
	collector := newEvictionRespCollector(dynamicConfig.DryRun, m.conf, m.emitter)
	var errList []error

	m.endpointLock.RLock()
	endpoints := make(map[string]endpointpkg.Endpoint, len(m.endpoints))
	for name, ep := range m.endpoints {
		endpoints[name] = ep
	}
	m.endpointLock.RUnlock()
	type pluginResult struct {
		name                   string
		evict                  *pluginapi.GetEvictPodsResponse
		threshold              *pluginapi.ThresholdMetResponse
		evictErr, thresholdErr error
	}
	// Concurrency is bounded by the already registered endpoint set. Each
	// endpoint has one worker and retains its existing RPC deadlines/order.
	results := make(chan pluginResult, len(endpoints))
	var workers sync.WaitGroup
	for name, ep := range endpoints {
		if ep == nil {
			continue
		}
		workers.Add(1)
		go func(name string, ep endpointpkg.Endpoint) {
			defer workers.Done()
			_ = m.emitter.StoreInt64(MetricsNameEvictionPluginCalled, 1, metrics.MetricTypeNameCount,
				metrics.MetricTag{Key: "name", Val: name})
			evict, evictErr := ep.GetEvictPods(ctx, &pluginapi.GetEvictPodsRequest{ActivePods: pods})
			threshold, thresholdErr := ep.ThresholdMet(ctx, &pluginapi.GetThresholdMetRequest{ActivePods: pods})
			results <- pluginResult{name: name, evict: evict, threshold: threshold, evictErr: evictErr, thresholdErr: thresholdErr}
		}(name, ep)
	}
	workers.Wait()
	close(results)
	for result := range results {
		pluginName, ep := result.name, endpoints[result.name]
		m.endpointLock.RLock()
		current := m.endpoints[pluginName] == ep
		m.endpointLock.RUnlock()
		if !current || ep.IsStopped() || ctx.Err() != nil {
			continue
		}
		if result.evictErr != nil {
			general.Errorf("calling GetEvictPods of plugin: %s failed with error: %v", pluginName, result.evictErr)
			errList = append(errList, result.evictErr)
		} else if result.evict != nil {
			collector.collectEvictPods(dynamicConfig.DryRun, pluginName, result.evict)
		}
		if result.thresholdErr != nil {
			general.Errorf("calling ThresholdMet of plugin: %s failed with error: %v", pluginName, result.thresholdErr)
			errList = append(errList, result.thresholdErr)
		} else if result.threshold != nil {
			collector.collectMetThreshold(dynamicConfig.DryRun, pluginName, result.threshold)
		}
	}

	if ctx.Err() != nil || m.conf.GetDynamicConfiguration() != dynamicConfig {
		return newEvictionRespCollector(m.conf.GetDynamicConfiguration().DryRun, m.conf, m.emitter), ctx.Err()
	}
	// track when a threshold was first observed
	now := m.clock.Now()
	thresholdsFirstObservedAt := thresholdsFirstObservedAt(collector.currentMetThresholds, m.thresholdsFirstObservedAt, now)
	thresholdsMet := thresholdsMetGracePeriod(thresholdsFirstObservedAt, now)
	logConfirmedThresholdMet(thresholdsMet)

	// track when a condition was last observed
	conditionsLastObservedAt := conditionsLastObservedAt(collector.currentConditions, m.conditionsLastObservedAt, now)
	// conditions report true if it has been observed within the transition period window
	conditions := conditionsObservedSince(conditionsLastObservedAt, m.conf.ConditionTransitionPeriod, now)
	logConfirmedConditions(conditions)

	m.conditionLock.Lock()
	m.conditions = conditions
	m.conditionsLastObservedAt = conditionsLastObservedAt
	m.thresholdsFirstObservedAt = thresholdsFirstObservedAt
	m.conditionLock.Unlock()

	// get eviction records for all candidate pods
	records := m.getEvictionRecords(ctx, collector.currentCandidatePods)

	for pluginName, threshold := range thresholdsMet {
		if threshold.MetType == pluginapi.ThresholdMetType_NOT_MET {
			general.Infof("resp from plugin: %s not met threshold", pluginName)
			continue
		}

		m.endpointLock.RLock()
		ep := m.endpoints[pluginName]
		currentEndpoint := ep != nil && ep == endpoints[pluginName]
		m.endpointLock.RUnlock()
		if !currentEndpoint || ep.IsStopped() {
			continue
		}

		activePods := pods
		candidateEvictionRecords := make([]*pluginapi.EvictionRecord, 0, len(threshold.CandidatePods))
		if len(threshold.CandidatePods) > 0 {
			// Candidate overrides must not restore protected pods or occupy TopN.
			activePods = m.filterEvictionCandidates(threshold.CandidatePods)

			// get eviction records only for the filtered candidates
			for _, pod := range activePods {
				if r, ok := records[string(pod.UID)]; ok {
					candidateEvictionRecords = append(candidateEvictionRecords, r)
				}
			}
		}

		topN := uint64(0)
		forceEvict := false
		if threshold.MetType == pluginapi.ThresholdMetType_HARD_MET {
			topN = 1
			forceEvict = true
		}

		resp, err := ep.GetTopEvictionPods(ctx, &pluginapi.GetTopEvictionPodsRequest{
			ActivePods:               activePods,
			TopN:                     topN,
			EvictionScope:            threshold.EvictionScope,
			CandidateEvictionRecords: candidateEvictionRecords,
		})
		m.endpointLock.RLock()
		currentEndpoint = m.endpoints[pluginName] == ep
		m.endpointLock.RUnlock()
		if !currentEndpoint || ep.IsStopped() || ctx.Err() != nil || m.conf.GetDynamicConfiguration() != dynamicConfig {
			continue
		}
		if err != nil {
			general.Errorf(" calling GetTopEvictionPods of plugin: %s failed with error: %v", pluginName, err)
			errList = append(errList, err)
			continue
		} else if resp == nil {
			general.Errorf(" calling GetTopEvictionPods of plugin: %s and getting nil resp", pluginName)
			continue
		} else if len(resp.TargetPods) == 0 {
			general.Warningf(" calling GetTopEvictionPods of plugin: %s and getting empty target pods", pluginName)
			continue
		}

		if forceEvict {
			collector.collectTopEvictionPods(dynamicConfig.DryRun, pluginName, threshold, resp)
		} else {
			collector.collectTopSoftEvictionPods(dynamicConfig.DryRun, pluginName, threshold, resp)
		}

	}

	return collector, errors.NewAggregate(errList)
}

func (m *EvictionManger) doNotify(softEvictPods map[string]*rule.RuledEvictPod) error {
	errList := make([]error, 0)

	for _, pod := range softEvictPods {
		if pod == nil || pod.EvictPod.Pod == nil {
			continue
		}

		if v, ok := pod.EvictPod.Pod.Annotations[apiconsts.PodAnnotationSoftEvictNotificationKey]; !ok || strings.ToLower(v) != "true" {
			continue
		}

		err := m.podNotifier.NotifyPod(pod)
		if err != nil {
			errList = append(errList, err)
		}
	}

	return errors.NewAggregate(errList)
}

func (m *EvictionManger) doEvict(softEvictPods, forceEvictPods map[string]*rule.RuledEvictPod) error {
	softEvictPods = filterOutCandidatePodsWithForcePods(softEvictPods, forceEvictPods)
	bestSuitedCandidate := m.getEvictPodFromCandidates(softEvictPods)
	if bestSuitedCandidate != nil && bestSuitedCandidate.Pod != nil {
		general.Infof(" choose best suited pod: %s/%s", bestSuitedCandidate.Pod.Namespace, bestSuitedCandidate.Pod.Name)
		forceEvictPods[string(bestSuitedCandidate.Pod.UID)] = bestSuitedCandidate
	}

	rpList := rule.RuledEvictPodList{}
	for _, rp := range forceEvictPods {
		if rp != nil && rp.EvictPod.Pod != nil && m.killStrategy.CandidateValidate(rp) {
			general.Infof(" ready to evict %s/%s, reason: %s", rp.Pod.Namespace, rp.Pod.Name, rp.Reason)
			rpList = append(rpList, rp)
		} else {
			general.Warningf(" found nil pod in forceEvictPods")
		}
	}

	err := m.killWithRules(rpList)
	if err != nil {
		general.Errorf(" got err: %v in EvictPods", err)
		return err
	}

	general.Infof(" evict %d pods in evictionmanager", len(rpList))
	_ = m.emitter.StoreInt64(MetricsNameVictimPodCNT, int64(len(rpList)), metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "type", Val: "total"})
	metricPodsToEvict(m.emitter, rpList, m.conf.GenericConfiguration.QoSConfiguration,
		m.conf.GenericEvictionConfiguration.PodMetricLabels, m.conf.GenericEvictionConfiguration.PodMetricAnnotations)
	return nil
}

// ValidatePlugin validates a plugin if the version is correct and the name has the format of an extended resource
func (m *EvictionManger) ValidatePlugin(pluginName string, endpoint string, versions []string) error {
	general.Infof(" got plugin %s at endpoint %s with versions %v", pluginName, endpoint, versions)

	if !m.isVersionCompatibleWithPlugin(versions) {
		return fmt.Errorf("manager version, %s, is not among plugin supported versions %v", pluginapi.Version, versions)
	}

	e, err := endpointpkg.NewRemoteEndpointImpl(endpoint, pluginName)
	if err != nil {
		return fmt.Errorf(" failed to dial resource plugin with socketPath %s: %v", endpoint, err)
	}
	defer e.Stop()

	// try to push authentication process as far as we can even in non-strict mode, it helps to identify who
	// registers this plugin
	tokenResp, tokenErr := e.GetToken(context.TODO())
	if tokenErr != nil {
		m.emitPluginValidateResult(pluginName, m.conf.StrictAuthentication, false, ValidateFailedReasonGetTokenFailed, UserUnknown)
		if m.conf.StrictAuthentication {
			return fmt.Errorf(" failed to get token:%v", tokenErr)
		}
		general.Warningf("no valid token for plugin %s:%v", pluginName, tokenErr)
		return nil
	}

	authInfo, authErr := m.cred.AuthToken(tokenResp.Token)
	if authErr != nil {
		m.emitPluginValidateResult(pluginName, m.conf.StrictAuthentication, false, ValidateFailedReasonAuthenticateFailed, UserUnknown)
		if m.conf.StrictAuthentication {
			return fmt.Errorf(" failed to verify token:%v", authErr)
		}
		general.Warningf("failed to verify token for plugin %s:%v", pluginName, authErr)
		return nil
	}

	general.Infof("user %v request to register plugin %v", authInfo.SubjectName(), pluginName)

	verifyErr := m.auth.Verify(authInfo, authorization.PermissionTypeEvictionPlugin)
	if verifyErr != nil {
		m.emitPluginValidateResult(pluginName, m.conf.StrictAuthentication, false, ValidateFailedReasonNoPermission, authInfo.SubjectName())
		if m.conf.StrictAuthentication {
			return err
		}
		return nil
	}

	m.emitPluginValidateResult(pluginName, m.conf.StrictAuthentication, true, "", authInfo.SubjectName())
	return nil
}

func (m *EvictionManger) emitPluginValidateResult(pluginName string, strict bool, valid bool, reason string, user string) {
	_ = m.emitter.StoreInt64(MetricsNameEvictionPluginValidate, 1, metrics.MetricTypeNameCount,
		metrics.MetricTag{Key: "name", Val: pluginName},
		metrics.MetricTag{Key: "strict", Val: strconv.FormatBool(strict)},
		metrics.MetricTag{Key: "valid", Val: strconv.FormatBool(valid)},
		metrics.MetricTag{Key: "reason", Val: reason},
		metrics.MetricTag{Key: "user", Val: user})
}

func (m *EvictionManger) RegisterPlugin(pluginName string, endpoint string, _ []string) error {
	general.Infof(" Registering Plugin %s at endpoint %s", pluginName, endpoint)

	e, err := endpointpkg.NewRemoteEndpointImpl(endpoint, pluginName)
	if err != nil {
		return fmt.Errorf(" failed to dial resource plugin with socketPath %s: %v", endpoint, err)
	}

	m.registerEndpoint(pluginName, e)

	return nil
}

func (m *EvictionManger) DeRegisterPlugin(pluginName string) {
	m.endpointLock.Lock()
	defer m.endpointLock.Unlock()

	if eI, ok := m.endpoints[pluginName]; ok {
		eI.Stop()
	}
}

func (m *EvictionManger) GetHandlerType() string {
	return registration.EvictionPlugin
}

func (m *EvictionManger) registerEndpoint(pluginName string, e endpointpkg.Endpoint) {
	m.endpointLock.Lock()
	defer m.endpointLock.Unlock()

	old, ok := m.endpoints[pluginName]
	if ok && !old.IsStopped() {
		general.Infof(" stop old endpoint: %s", pluginName)
		old.Stop()
	}

	m.endpoints[pluginName] = e
	e.Start()

	general.Infof(" registered endpoint %s", pluginName)
}

func (m *EvictionManger) isVersionCompatibleWithPlugin(versions []string) bool {
	for _, version := range versions {
		for _, supportedVersion := range pluginapi.SupportedVersions {
			if version == supportedVersion {
				return true
			}
		}
	}
	return false
}

// killWithRules send killing requests according to pre-defined rules
// currently, we will use FIFO (with rate limiting) to
func (m *EvictionManger) killWithRules(rpList rule.RuledEvictPodList) error {
	// withdraw previous candidate killing pods by set override params as true
	m.killQueue.Add(rpList, true)
	return m.podKiller.EvictPods(m.killQueue.Pop())
}

// getEvictPodFromCandidates returns the most critical pod to be evicted
func (m *EvictionManger) getEvictPodFromCandidates(candidateEvictPods map[string]*rule.RuledEvictPod) *rule.RuledEvictPod {
	rpList := rule.RuledEvictPodList{}
	for _, rp := range candidateEvictPods {
		// only killing pods that pass candidate validation
		if rp != nil && rp.Pod != nil && m.killStrategy.CandidateValidate(rp) {
			// do NOT select soft evict pod with notification-enable as candidate
			if v, ok := rp.Pod.Annotations[apiconsts.PodAnnotationSoftEvictNotificationKey]; ok && strings.ToLower(v) == "true" {
				continue
			}
			rpList = append(rpList, rp)
		}
	}
	if len(rpList) == 0 {
		return nil
	}

	m.killStrategy.CandidateSort(rpList)
	return rpList[len(rpList)-1]
}

func (m *EvictionManger) getEvictionRecords(ctx context.Context, pods map[string]*v1.Pod) map[string]*pluginapi.EvictionRecord {
	begin := time.Now()
	defer func() {
		costs := time.Since(begin)
		general.InfoS("finished", "costs", costs, "pods", len(pods))
		_ = m.emitter.StoreInt64(MetricsNameGetEvictionRecordCost, costs.Microseconds(), metrics.MetricTypeNameRaw)
	}()

	podList := make([]*v1.Pod, 0, len(pods))
	for _, pod := range pods {
		podList = append(podList, pod)
	}

	records, err := m.recordManager.GetEvictionRecords(ctx, podList)
	if err != nil {
		general.Errorf("failed to get eviction records:%v", err)
		_ = m.emitter.StoreInt64(MetricsNameGetEvictionRecordFailed, 1, metrics.MetricTypeNameCount)
		return nil
	}

	result := make(map[string]*pluginapi.EvictionRecord)
	for uid, r := range records {
		result[uid] = toEvictionRecord(uid, r)
	}

	return result
}

func toEvictionRecord(uid string, r record.EvictionRecord) *pluginapi.EvictionRecord {
	return &pluginapi.EvictionRecord{
		Uid:                uid,
		HasPdb:             r.HasPDB,
		Buckets:            toBuckets(r.Buckets),
		DisruptionsAllowed: r.DisruptionsAllowed,
		CurrentHealthy:     r.CurrentHealthy,
		DesiredHealthy:     r.DesiredHealthy,
		ExpectedPods:       r.ExpectedPods,
	}
}

func toBuckets(r record.Buckets) *pluginapi.Buckets {
	list := make([]*pluginapi.Bucket, 0, len(r.List))
	for _, bucket := range r.List {
		list = append(list, &pluginapi.Bucket{
			Time:     bucket.Time,
			Count:    bucket.Count,
			Duration: bucket.Duration,
		})
	}
	return &pluginapi.Buckets{
		List: list,
	}
}

// thresholdsFirstObservedAt merges the input set of thresholds with the previous observation to determine when active set of thresholds were initially met.
func thresholdsFirstObservedAt(thresholds map[string]*pluginapi.ThresholdMetResponse, lastObservedAt map[string]thresholdObservedAt, now time.Time) map[string]thresholdObservedAt {
	results := make(map[string]thresholdObservedAt)
	for pluginName, threshold := range thresholds {
		if threshold == nil {
			continue
		}

		observedAt, found := lastObservedAt[pluginName]
		if !found {
			observedAt = thresholdObservedAt{
				timestamp: now,
			}
		}
		observedAt.threshold = proto.Clone(threshold).(*pluginapi.ThresholdMetResponse)

		results[pluginName] = observedAt
	}
	return results
}

// conditionsLastObservedAt merges the input with the previous observation to determine when a condition was most recently met.
func conditionsLastObservedAt(conditions map[string]*pluginapi.Condition, lastObservedAt map[string]conditionObservedAt, now time.Time) map[string]conditionObservedAt {
	results := make(map[string]conditionObservedAt)

	// the input conditions were observed "now"
	for conditionName, condition := range conditions {
		results[conditionName] = conditionObservedAt{
			condition: proto.Clone(condition).(*pluginapi.Condition),
			timestamp: now,
		}
	}

	// the conditions that were not observed now are merged in with their old time
	for key, value := range lastObservedAt {
		_, found := results[key]
		if !found {
			results[key] = value
		}
	}
	return results
}

// conditionsObservedSince returns the set of conditions that have been observed within the specified period
func conditionsObservedSince(conditionsObservedAt map[string]conditionObservedAt, period time.Duration, now time.Time) map[string]*pluginapi.Condition {
	results := make(map[string]*pluginapi.Condition)

	for conditionName, observedAt := range conditionsObservedAt {
		duration := now.Sub(observedAt.timestamp)
		if duration < period {
			results[conditionName] = proto.Clone(observedAt.condition).(*pluginapi.Condition)
		}
	}
	return results
}

// thresholdsMetGracePeriod returns the set of thresholds that have satisfied associated grace period
func thresholdsMetGracePeriod(thresholdsObservedAt map[string]thresholdObservedAt, now time.Time) map[string]*pluginapi.ThresholdMetResponse {
	results := make(map[string]*pluginapi.ThresholdMetResponse)

	for pluginName, observedAt := range thresholdsObservedAt {
		if observedAt.threshold == nil {
			general.Errorf(" met nil threshold in observedAt of plugin: %s", pluginName)
			continue
		}

		duration := now.Sub(observedAt.timestamp)
		if duration.Seconds() < float64(observedAt.threshold.GracePeriodSeconds) {
			general.InfoS(" eviction criteria not yet met", "threshold", observedAt.threshold.String(), "duration", duration)
			continue
		}
		results[pluginName] = proto.Clone(observedAt.threshold).(*pluginapi.ThresholdMetResponse)
	}
	return results
}

// filterOutCandidatePodsWithForcePods returns candidateEvictPods that are not forced to be evicted
func filterOutCandidatePodsWithForcePods(candidateEvictPods, forceEvictPods map[string]*rule.RuledEvictPod) map[string]*rule.RuledEvictPod {
	ret := make(map[string]*rule.RuledEvictPod)

	for podUID, pod := range candidateEvictPods {
		if forceEvictPods[podUID] != nil {
			continue
		}

		ret[podUID] = pod
	}

	return ret
}

func logConfirmedConditions(conditions map[string]*pluginapi.Condition) {
	if len(conditions) == 0 {
		general.Infof(" there is no condition confirmed")
	}

	for _, condition := range conditions {
		if condition == nil {
			continue
		}

		general.Infof(" confirmed condition: %s", condition.String())
	}
}

func logConfirmedThresholdMet(thresholds map[string]*pluginapi.ThresholdMetResponse) {
	if len(thresholds) == 0 {
		general.Infof(" there is no met threshold confirmed")
	}

	for pluginName, threshold := range thresholds {
		if threshold == nil {
			continue
		}

		general.Infof(" confirmed met threshold: %s from plugin: %s", threshold.String(), pluginName)
	}
}

func metricPodsToEvict(emitter metrics.MetricEmitter, rpList rule.RuledEvictPodList, qosConfig *generic.QoSConfiguration,
	podMetricLabels, podMetricAnnotations sets.String,
) {
	if emitter == nil {
		general.Errorf(" metricPodsToEvict got nil emitter")
		return
	}

	for _, rp := range rpList {
		if rp != nil && rp.EvictionPluginName != "" {
			metricsPodToEvict(emitter, qosConfig, rp.EvictionPluginName, rp.Pod, false, podMetricLabels, podMetricAnnotations)
		}
	}
}

func metricsPodToEvict(emitter metrics.MetricEmitter, qosConfig *generic.QoSConfiguration, pluginName string, pod *v1.Pod,
	dryRun bool, podMetricLabels, podMetricAnnotations sets.String,
) {
	podQosLevel := "unknown"
	if qosConfig != nil {
		qosLevel, err := qosConfig.GetQoSLevelForPod(pod)
		if err == nil {
			podQosLevel = qosLevel
		}
	}
	metricKey := MetricsNameVictimPodCNT
	if dryRun {
		metricKey = MetricsNameDryRunVictimPodCNT
	}

	metricTags := []metrics.MetricTag{
		{Key: "name", Val: pluginName},
		{Key: "type", Val: "plugin"},
		{Key: "victim_ns", Val: pod.Namespace},
		{Key: "victim_name", Val: pod.Name},
		{Key: "qos", Val: podQosLevel},
		{Key: metricsTagKeyNativeQoS, Val: string(qos.GetPodQOS(pod))},
		{Key: "priority", Val: genPodPriorityMetricValue(pod)},
	}
	if pod.Labels != nil {
		for _, metricLabel := range podMetricLabels.List() {
			metricValue, ok := pod.Labels[metricLabel]
			if ok {
				metricTags = append(metricTags, metrics.MetricTag{
					Key: genPodLabelMetricKey(metricLabel),
					Val: metricValue,
				})
			}
		}
	}
	for _, metricAnnotation := range podMetricAnnotations.List() {
		metricValue := UserUnknown
		if pod.Annotations != nil {
			if val, ok := pod.Annotations[metricAnnotation]; ok && val != "" {
				metricValue = val
			}
		}
		metricTags = append(metricTags, metrics.MetricTag{
			Key: genPodAnnotationMetricKey(metricAnnotation),
			Val: metricValue,
		})
	}
	_ = emitter.StoreInt64(metricKey, 1, metrics.MetricTypeNameRaw, metricTags...)
}

func genPodLabelMetricKey(key string) string {
	key = strings.ReplaceAll(key, "-", "_")
	return strings.Join([]string{MetricsPodLabelPrefix, key}, "_")
}

func genPodAnnotationMetricKey(key string) string {
	key = strings.ReplaceAll(key, "-", "_")
	return strings.Join([]string{MetricsPodAnnotationPrefix, key}, "_")
}

func genPodPriorityMetricValue(pod *v1.Pod) string {
	if pod == nil || pod.Spec.Priority == nil {
		return "empty"
	}

	return fmt.Sprintf("%d", *pod.Spec.Priority)
}
