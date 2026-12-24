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

package plugin

import (
	"context"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	v1qos "k8s.io/kubernetes/pkg/apis/core/v1/helper/qos"

	"github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	katalystapiconsts "github.com/kubewharf/katalyst-api/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/helper"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/tmo"
	tmoconf "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/tmo"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	katalystcoreconsts "github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/native"
)

const (
	TransparentMemoryOffloading = "transparent-memory-offloading"

	MetricMemoryOffloading = "memory_offloading"
)

const (
	InactiveProbe            = 0.1
	OffloadingSizeScaleCoeff = 1.05
	CacheMappedCoeff         = 2
	CacheExceptMappedCoeff   = 2

	minSizeCacheExceptMap = 1 * 1024 * 1024
)

const (
	DummyTMOBlockFnName             string = "dummy-tmo-block-fn"
	FromDynamicConfigTMOBlockFnName string = "tmo-block-func-from-dynamic-config"
)

// TMO policy funcs to calculate memory offloading size
var tmoPolicyFuncs sync.Map

// TMO block funcs to filter the containers required to disable TMO
var tmoBlockFuncs sync.Map

type TmoStats struct {
	obj                  string
	qosLevel             string
	memUsage             float64
	memInactive          float64
	memInactiveFile      uint64
	memPsiAvg60          float64
	pgscan               float64
	pgsteal              float64
	refault              float64
	refaultActivate      float64
	cache                float64
	mapped               float64
	offloadingTargetSize float64
}

type TmoPolicyFn func(
	lastStats TmoStats,
	currStats TmoStats,
	conf *tmoconf.TMOConfigDetail,
	emitter metrics.MetricEmitter) (error, float64)

func psiPolicyFunc(lastStats TmoStats, currStats TmoStats, conf *tmoconf.TMOConfigDetail, emitter metrics.MetricEmitter) (error, float64) {
	if conf.PSIPolicyConf == nil {
		return errors.New("psi policy requires psi policy configuration"), 0
	}
	result := math.Max(0, 1-(currStats.memPsiAvg60)/(conf.PSIPolicyConf.PsiAvg60Threshold)) * conf.PSIPolicyConf.MaxProbe * currStats.memUsage

	general.InfoS("psi info", "obj", currStats.obj, "memPsiAvg60", currStats.memPsiAvg60, "psiAvg60Threshold",
		conf.PSIPolicyConf.PsiAvg60Threshold, "maxProbe", conf.PSIPolicyConf.MaxProbe, "memUsage", currStats.memUsage,
		"result", result)
	_ = emitter.StoreFloat64(MetricMemoryOffloading, result, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "policy", Val: string(v1alpha1.TMOPolicyNamePSI)},
		metrics.MetricTag{Key: "obj", Val: currStats.obj},
		metrics.MetricTag{Key: "qos_level", Val: currStats.qosLevel})
	return nil, result
}

func refaultPolicyFunc(lastStats TmoStats, currStats TmoStats, conf *tmoconf.TMOConfigDetail, emitter metrics.MetricEmitter) (error, float64) {
	if conf.RefaultPolicyConf == nil {
		return errors.New("refault policy requires refault policy configurations"), 0
	}
	pgscanDelta := currStats.pgscan - lastStats.pgscan
	pgstealDelta := currStats.pgsteal - lastStats.pgsteal
	refaultDelta := currStats.refaultActivate - lastStats.refaultActivate
	reclaimAccuracyRatio := 1.0
	reclaimScanEfficiencyRatio := 1.0
	if pgstealDelta > 0 && pgscanDelta > 0 {
		reclaimAccuracyRatio = 1 - refaultDelta/pgstealDelta
		reclaimScanEfficiencyRatio = pgstealDelta / pgscanDelta
	}

	var result float64
	if reclaimAccuracyRatio < conf.RefaultPolicyConf.ReclaimAccuracyTarget || reclaimScanEfficiencyRatio < conf.RefaultPolicyConf.ReclaimScanEfficiencyTarget {
		// Decrease offloading size if detecting the reclaim accuracy or scan efficiency is below the targets
		result = math.Max(0, lastStats.offloadingTargetSize*reclaimAccuracyRatio)
	} else {
		// Try to increase offloading size but make sure not exceed the max probe of memory usage and 10% of inactive memory when the target size of last round is relatively small,
		// which means reclaim accuracy and reclaim scan efficiency is low.
		result = math.Min(math.Max(lastStats.offloadingTargetSize*OffloadingSizeScaleCoeff, currStats.memInactive*InactiveProbe), currStats.memUsage*conf.RefaultPolicyConf.MaxProbe)
	}
	general.InfoS("refault info", "obj", currStats.obj, "reclaimAccuracyRatio", reclaimAccuracyRatio, "ReclaimAccuracyTarget", conf.RefaultPolicyConf.ReclaimAccuracyTarget,
		"reclaimScanEfficiencyRatio", reclaimScanEfficiencyRatio, "ReclaimScanEfficiencyTarget", conf.RefaultPolicyConf.ReclaimScanEfficiencyTarget,
		"refaultDelta", refaultDelta, "pgstealDelta", pgstealDelta, "pgscanDelta", pgscanDelta, "lastOffloadingTargetSize", general.FormatMemoryQuantity(lastStats.offloadingTargetSize),
		"result", general.FormatMemoryQuantity(result))
	_ = emitter.StoreFloat64(MetricMemoryOffloading, result, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "policy", Val: string(v1alpha1.TMOPolicyNameRefault)},
		metrics.MetricTag{Key: "obj", Val: currStats.obj},
		metrics.MetricTag{Key: "qos_level", Val: currStats.qosLevel})
	return nil, result
}

func integratedPolicyFunc(lastStats TmoStats, currStats TmoStats, conf *tmoconf.TMOConfigDetail, emitter metrics.MetricEmitter) (error, float64) {
	err, targetSizeFromPSI := psiPolicyFunc(lastStats, currStats, conf, emitter)
	if err != nil {
		return err, 0
	}
	err, targetSizeFromRefault := refaultPolicyFunc(lastStats, currStats, conf, emitter)
	if err != nil {
		return err, 0
	}
	result := math.Min(targetSizeFromPSI, targetSizeFromRefault)

	_ = emitter.StoreFloat64(MetricMemoryOffloading, result, metrics.MetricTypeNameRaw,
		metrics.MetricTag{Key: "policy", Val: string(v1alpha1.TMOPolicyNameIntegrated)},
		metrics.MetricTag{Key: "obj", Val: currStats.obj},
		metrics.MetricTag{Key: "qos_level", Val: currStats.qosLevel})
	return err, result
}

type TMOBlockFn func(ci *types.ContainerInfo, conf interface{}, dynamicConf interface{}) bool

func DummyTMOBlockFn(ci *types.ContainerInfo, conf interface{}, dynamicConf interface{}) bool {
	return false
}

func init() {
	RegisterTMOPolicyFunc(v1alpha1.TMOPolicyNamePSI, psiPolicyFunc)
	RegisterTMOPolicyFunc(v1alpha1.TMOPolicyNameRefault, refaultPolicyFunc)
	RegisterTMOPolicyFunc(v1alpha1.TMOPolicyNameIntegrated, integratedPolicyFunc)
	RegisterTMOBlockFunc(DummyTMOBlockFnName, DummyTMOBlockFn)
}

func RegisterTMOPolicyFunc(policyName v1alpha1.TMOPolicyName, tmoPolicyFn TmoPolicyFn) {
	tmoPolicyFuncs.Store(policyName, tmoPolicyFn)
}

func RegisterTMOBlockFunc(blockFnName string, blockFn TMOBlockFn) {
	tmoBlockFuncs.Store(blockFnName, blockFn)
}

func TMOBlockFnFromDynamicConfig(ci *types.ContainerInfo, extraConf interface{}, dynamicConf interface{}) bool {
	if conf, ok := dynamicConf.(*tmoconf.TMOBlockConfig); ok && conf != nil {
		if (conf.LabelsSelector != nil && conf.LabelsSelector.Matches(labels.Set(ci.Labels))) ||
			(conf.AnnotationsSelector != nil && conf.AnnotationsSelector.Matches(labels.Set(ci.Annotations))) {
			return true
		}
	}
	return false
}

type transparentMemoryOffloading struct {
	conf                *config.Configuration
	extraConf           interface{}
	mutex               sync.RWMutex
	metaReader          metacache.MetaReader
	metaServer          *metaserver.MetaServer
	emitter             metrics.MetricEmitter
	containerTmoEngines map[katalystcoreconsts.PodContainerName]TmoEngine
	cgpathTmoEngines    map[string]TmoEngine

	lastDyingCGReclaimTime  time.Time
	enableDyingMemcgReclaim bool

	// readDir overrides os.ReadDir for the dying-memcg-reclaim directory scan.
	// When nil, os.ReadDir is used. Tests inject a fake to avoid touching the
	// global mock registry / real cgroupfs.
	readDir func(string) ([]os.DirEntry, error)
}

type TmoEngine interface {
	GetContainerInfo() *types.ContainerInfo
	GetCgpath() string
	LoadConf(*tmo.TMOConfigDetail)
	GetConf() *tmo.TMOConfigDetail
	CalculateOffloadingTargetSize()
	GetOffloadingTargetSize() float64
}

type tmoEngineInstance struct {
	workingRounds        int64
	containerInfo        *types.ContainerInfo // only valid when this tmo engine is working on container
	cgpath               string
	metaServer           *metaserver.MetaServer
	emitter              metrics.MetricEmitter
	conf                 *tmo.TMOConfigDetail
	lastTime             time.Time
	lastStats            TmoStats
	offloadingTargetSize float64

	// getStatsImpl overrides the per-engine metric scrape. When nil, the real
	// getStats method (which reads from metaServer) is used. Tests inject a
	// fake so they do not need to patch the global function with mockey.
	getStatsImpl func() (TmoStats, error)
	// policyFuncOverride overrides the global tmoPolicyFuncs lookup. When nil,
	// the global registry is consulted. Tests inject a fake to avoid racing on
	// the shared map.
	policyFuncOverride TmoPolicyFn
}

func NewTmoEngineInstance(obj interface{}, metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter, tmoConf *tmo.TransparentMemoryOffloadingConfiguration) *tmoEngineInstance {
	tmoEngine := &tmoEngineInstance{
		workingRounds: 0,
		metaServer:    metaServer,
		emitter:       emitter,
		conf:          tmo.NewTMOConfigDetail(tmoConf.DefaultConfigurations),
	}
	tmoEngine.getStatsImpl = tmoEngine.getStats
	if path, ok := obj.(string); ok {
		tmoEngine.cgpath = path
	}
	if ci, ok := obj.(*types.ContainerInfo); ok {
		tmoEngine.containerInfo = ci
	}
	return tmoEngine
}

func (tmoEngine *tmoEngineInstance) GetConf() *tmo.TMOConfigDetail {
	return tmoEngine.conf
}

func (tmoEngine *tmoEngineInstance) getStats() (TmoStats, error) {
	tmoStats := &TmoStats{}
	var err error
	getCgroupMetrics := func(metaserver *metaserver.MetaServer, absPath string) error {
		relativePath, err := filepath.Rel(common.CgroupFSMountPoint, absPath)
		if err != nil {
			return err
		}
		// make sure the relative path with prefix '/' has already been added to GeneralRelativeCgroupPaths,
		// otherwise the MalachiteMetricsProvisioner will not fetch and store the metrics for these cgroup paths.
		relativePath = "/" + relativePath
		psiAvg60, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemPsiAvg60Cgroup)
		if err != nil {
			return err
		}
		pgsteal, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemPgstealCgroup)
		if err != nil {
			return err
		}
		pgscan, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemPgscanCgroup)
		if err != nil {
			return err
		}
		refault, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemWorkingsetRefaultCgroup)
		if err != nil {
			return err
		}
		refaultActivate, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemWorkingsetActivateCgroup)
		if err != nil {
			return err
		}
		memUsage, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemUsageCgroup)
		if err != nil {
			return err
		}
		memInactiveAnon, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemInactiveAnonCgroup)
		if err != nil {
			return err
		}
		memInactiveFile, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemInactiveFileCgroup)
		if err != nil {
			return err
		}
		memCache, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemCacheCgroup)
		if err != nil {
			return err
		}
		memMappedFile, err := metaserver.GetCgroupMetric(relativePath, consts.MetricMemMappedCgroup)
		if err != nil {
			return err
		}
		tmoStats.memUsage = memUsage.Value
		tmoStats.memInactive = memInactiveFile.Value + memInactiveAnon.Value
		tmoStats.memInactiveFile = uint64(memInactiveFile.Value)
		tmoStats.memPsiAvg60 = psiAvg60.Value
		tmoStats.pgsteal = pgsteal.Value
		tmoStats.pgscan = pgscan.Value
		tmoStats.refault = refault.Value
		tmoStats.refaultActivate = refaultActivate.Value
		tmoStats.cache = memCache.Value
		tmoStats.mapped = memMappedFile.Value
		tmoStats.offloadingTargetSize = tmoEngine.offloadingTargetSize
		general.Infof("Memory Usage of Cgroup %s, memUsage: %v, cache: %v, mapped: %v", tmoEngine.cgpath, memUsage.Value, memCache.Value, memMappedFile.Value)
		return nil
	}
	getContainerMetrics := func(metaserver *metaserver.MetaServer, podUID string, containerName string) error {
		psiAvg60, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemPsiAvg60Container)
		if err != nil {
			return err
		}
		pgsteal, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemPgstealContainer)
		if err != nil {
			return err
		}
		pgscan, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemPgscanContainer)
		if err != nil {
			return err
		}
		refault, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetRefaultContainer)
		if err != nil {
			return err
		}
		refaultActivate, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetActivateContainer)
		if err != nil {
			return err
		}
		memUsage, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemUsageContainer)
		if err != nil {
			return err
		}
		memInactiveAnon, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemInactiveAnonContainer)
		if err != nil {
			return err
		}
		memInactiveFile, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemInactiveFileContainer)
		if err != nil {
			return err
		}
		memCache, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemCacheContainer)
		if err != nil {
			return err
		}
		memMappedFile, err := metaserver.GetContainerMetric(podUID, containerName, consts.MetricMemMappedContainer)
		if err != nil {
			return err
		}
		tmoStats.memUsage = memUsage.Value
		tmoStats.memInactiveFile = uint64(memInactiveFile.Value)
		tmoStats.memInactive = memInactiveFile.Value + memInactiveAnon.Value
		tmoStats.memPsiAvg60 = psiAvg60.Value
		tmoStats.pgsteal = pgsteal.Value
		tmoStats.pgscan = pgscan.Value
		tmoStats.refault = refault.Value
		tmoStats.refaultActivate = refaultActivate.Value
		tmoStats.cache = memCache.Value
		tmoStats.mapped = memMappedFile.Value
		tmoStats.offloadingTargetSize = tmoEngine.offloadingTargetSize
		general.Infof("Memory Usage of Pod %v, Container %v, memUsage: %v, cache: %v, mapped: %v", podUID, containerName, memUsage.Value, memCache.Value, memMappedFile.Value)
		return nil
	}

	if tmoEngine.containerInfo == nil {
		err = getCgroupMetrics(tmoEngine.metaServer, tmoEngine.cgpath)
		tmoStats.obj = tmoEngine.cgpath
		tmoStats.qosLevel = tmoEngine.cgpath
	} else {
		err = getContainerMetrics(tmoEngine.metaServer, tmoEngine.containerInfo.PodUID, tmoEngine.containerInfo.ContainerName)
		tmoStats.obj = strings.Join([]string{tmoEngine.containerInfo.PodNamespace, tmoEngine.containerInfo.PodName}, "/")
		tmoStats.qosLevel = tmoEngine.containerInfo.QoSLevel
	}
	return *tmoStats, err
}

func (tmoEngine *tmoEngineInstance) GetOffloadingTargetSize() float64 {
	return tmoEngine.offloadingTargetSize
}

func (tmoEngine *tmoEngineInstance) GetContainerInfo() *types.ContainerInfo {
	return tmoEngine.containerInfo
}

func (tmoEngine *tmoEngineInstance) GetCgpath() string {
	return tmoEngine.cgpath
}

func (tmoEngine *tmoEngineInstance) shouldSkipSwapReclaim() (bool, error) {
	if !tmoEngine.conf.EnableSwap {
		return false, nil
	}

	if tmoEngine.metaServer == nil {
		return false, errors.New("meta server is nil")
	}

	swapTotal, err := tmoEngine.metaServer.GetNodeMetric(consts.MetricMemSwapTotalSystem)
	if err != nil {
		return false, errors.Wrap(err, "get system swap total metric")
	}

	if swapTotal.Value <= 0 {
		return false, nil
	}

	swapFree, err := tmoEngine.metaServer.GetNodeMetric(consts.MetricMemSwapFreeSystem)
	if err != nil {
		return false, errors.Wrap(err, "get system swap free metric")
	}

	if tmoEngine.conf.SwapFreeThresholdRatio < 0 || tmoEngine.conf.SwapFreeThresholdRatio > 1 {
		return false, errors.Errorf("invalid swap free threshold ratio: %v", tmoEngine.conf.SwapFreeThresholdRatio)
	}

	swapFreeRatio := swapFree.Value / swapTotal.Value
	if swapFreeRatio <= tmoEngine.conf.SwapFreeThresholdRatio {
		general.InfoS("skip reclaim due to low swap free ratio", "swapFree", swapFree.Value,
			"swapTotal", swapTotal.Value, "swapFreeRatio", swapFreeRatio, "threshold", tmoEngine.conf.SwapFreeThresholdRatio)
		return true, nil
	}

	return false, nil
}

func (tmoEngine *tmoEngineInstance) LoadConf(detail *tmo.TMOConfigDetail) {
	tmoEngine.conf.EnableTMO = detail.EnableTMO
	tmoEngine.conf.EnableSwap = detail.EnableSwap
	tmoEngine.conf.SwapFreeThresholdRatio = detail.SwapFreeThresholdRatio
	tmoEngine.conf.ReservedInactiveFile = detail.ReservedInactiveFile
	tmoEngine.conf.Interval = detail.Interval
	tmoEngine.conf.PolicyName = detail.PolicyName
	if psiPolicyConfDynamic := detail.PSIPolicyConf; psiPolicyConfDynamic != nil {
		tmoEngine.conf.PSIPolicyConf.MaxProbe = psiPolicyConfDynamic.MaxProbe
		tmoEngine.conf.PSIPolicyConf.PsiAvg60Threshold = psiPolicyConfDynamic.PsiAvg60Threshold
	}
	if refaultPolicyConfDynamic := detail.RefaultPolicyConf; refaultPolicyConfDynamic != nil {
		tmoEngine.conf.RefaultPolicyConf.MaxProbe = refaultPolicyConfDynamic.MaxProbe
		tmoEngine.conf.RefaultPolicyConf.ReclaimAccuracyTarget = refaultPolicyConfDynamic.ReclaimAccuracyTarget
		tmoEngine.conf.RefaultPolicyConf.ReclaimScanEfficiencyTarget = refaultPolicyConfDynamic.ReclaimScanEfficiencyTarget
	}
}

func (tmoEngine *tmoEngineInstance) CalculateOffloadingTargetSize() {
	tmoEngine.offloadingTargetSize = 0
	if !tmoEngine.conf.EnableTMO {
		return
	}
	currTime := time.Now()
	if currTime.Sub(tmoEngine.lastTime) < tmoEngine.conf.Interval {
		tmoEngine.offloadingTargetSize = 0
		return
	}

	currStats, err := tmoEngine.getStatsImpl()
	if err != nil {
		general.Infof("Failed to get metrics %v", err)
		return
	}

	policyFunc := tmoEngine.policyFuncOverride
	if policyFunc == nil {
		if fn, ok := tmoPolicyFuncs.Load(tmoEngine.conf.PolicyName); ok {
			policyFunc, _ = fn.(TmoPolicyFn)
		}
	}
	if policyFunc != nil {
		skipReclaim, err := tmoEngine.shouldSkipSwapReclaim()
		if err != nil {
			general.ErrorS(err, "Failed to check swap usage before reclaim")
		} else if skipReclaim {
			tmoEngine.offloadingTargetSize = 0
			return
		}

		// If swap is not enabled and the cache size is close to the mapped file size,
		// skip the reclaim process. This is a protective measure to avoid reclaiming
		// potentially useful page cache when swap is disabled, as reclaiming might
		// lead to performance degradation if the pages are needed again soon.
		if !tmoEngine.conf.EnableSwap && currStats.cache < CacheMappedCoeff*currStats.mapped {
			general.Infof("Tmo obj: %s cache is close to mapped, skip reclaim", currStats.obj)
			tmoEngine.offloadingTargetSize = 0
			return
		}
		err, targetFromPolicy := policyFunc(tmoEngine.lastStats, currStats, tmoEngine.conf, tmoEngine.emitter)
		if err != nil {
			general.ErrorS(err, "Failed to calculate offloading memory size")
			return
		}

		// Calculate the cache size excluding the mapped size,
		// which is a primary candidate for offloading.
		cacheExceptMapped := currStats.cache - currStats.mapped

		// Determine the final target offloading size.
		// It's calculated as the maximum of two values:
		// 1. A fraction of the cache size excluding mapped files (cacheExceptMapped), with a minimum floor (minSizeCacheExceptMap).
		// 2. The target size suggested by the policy function (targetFromPolicy).
		// The result is capped by targetFromPolicy and floored at 0 to ensure it's a non-negative value
		// and does not exceed the policy's recommendation.
		targetSize := math.Max(0, math.Min(math.Max(CacheExceptMappedCoeff*cacheExceptMapped, minSizeCacheExceptMap), targetFromPolicy))

		// ReservedInactiveFile should be checked in file-reclaiming-only mode
		if !tmoEngine.conf.EnableSwap && tmoEngine.conf.ReservedInactiveFile > 0 {
			inactiveFile := currStats.memInactiveFile
			maxReclaimable := float64(inactiveFile) - float64(tmoEngine.conf.ReservedInactiveFile) - CacheMappedCoeff*currStats.mapped

			if targetSize > maxReclaimable {
				targetSize = math.Max(0, maxReclaimable)
			}
		}
		general.InfoS("Handle targetSize from policy", "Tmo obj:", currStats.obj, "targetFromPolicy:", targetFromPolicy,
			"cacheExceptMapped", cacheExceptMapped, "targetSize", targetSize)

		tmoEngine.offloadingTargetSize = targetSize
		currStats.offloadingTargetSize = targetSize
		tmoEngine.lastStats = currStats
		tmoEngine.lastTime = currTime
	}
}

// TMOEffectiveQoSLevel returns the qos level used to select the TMO reclaim configuration,
// together with whether TMO is applicable to this container at all.
//
// the rules are:
//   - reclaimed_cores and system_cores are identified by their own cgroups, and are passed
//     through untouched;
//   - pods declared as dedicated_cores keep dedicated_cores, whatever native QoS class they
//     are assigned;
//   - pods declared as shared_cores are narrowed by their native QoS class: Burstable or BestEffort
//     reuses shared_cores config; Guaranteed is treated as dedicated_cores;
//   - other unknown combinations are not applicable.
func TMOEffectiveQoSLevel(declaredQoSLevel, nativeQoSClass string) (string, bool) {
	switch declaredQoSLevel {
	case katalystapiconsts.PodAnnotationQoSLevelReclaimedCores,
		katalystapiconsts.PodAnnotationQoSLevelSystemCores,
		katalystapiconsts.PodAnnotationQoSLevelDedicatedCores:
		return declaredQoSLevel, true
	case katalystapiconsts.PodAnnotationQoSLevelSharedCores:
		switch nativeQoSClass {
		case string(corev1.PodQOSBurstable):
			return katalystapiconsts.PodAnnotationQoSLevelSharedCores, true
		case string(corev1.PodQOSBestEffort):
			return katalystapiconsts.PodAnnotationQoSLevelSharedCores, true
		case string(corev1.PodQOSGuaranteed):
			return katalystapiconsts.PodAnnotationQoSLevelDedicatedCores, true
		}
	}
	return "", false
}

func NewTransparentMemoryOffloading(conf *config.Configuration, extraConfig interface{}, metaReader metacache.MetaReader, metaServer *metaserver.MetaServer, emitter metrics.MetricEmitter) MemoryAdvisorPlugin {
	return &transparentMemoryOffloading{
		conf:                conf,
		extraConf:           extraConfig,
		metaReader:          metaReader,
		metaServer:          metaServer,
		emitter:             emitter,
		containerTmoEngines: make(map[consts.PodContainerName]TmoEngine),
		cgpathTmoEngines:    make(map[string]TmoEngine),
		// enableDyingMemcgReclaim: getEnvBool(DyingMemcgReclaimEnv, true),
		enableDyingMemcgReclaim: conf.QoSAwarePluginConfiguration.EnableDyingMemcgReclaim,
	}
}

func (tmo *transparentMemoryOffloading) Reconcile(status *types.MemoryPressureStatus) error {
	dynamicConf := tmo.conf.GetDynamicConfiguration().TransparentMemoryOffloadingConfiguration
	if dynamicConf.BlockConfig != nil {
		RegisterTMOBlockFunc(FromDynamicConfigTMOBlockFnName, TMOBlockFnFromDynamicConfig)
	}
	podContainerNamesMap := make(map[katalystcoreconsts.PodContainerName]bool)
	podList, err := tmo.metaServer.GetPodList(context.Background(), native.PodIsActive)
	if err != nil {
		general.Infof("Failed to get pod list: %v", err)
		return err
	}

	for _, pod := range podList {
		if pod == nil {
			general.Infof("Get nil pod from meta server.")
			continue
		}
		// TMO currently operates on Kubernetes container metrics only. Whole-Pod
		// targets remain excluded even when their metric mapping is unavailable.
		_, handled, resolveErr := tmo.metaServer.ResolvePodMetricTarget(context.Background(), pod)
		if handled || resolveErr != nil {
			continue
		}

		qos, err := tmo.conf.QoSConfiguration.GetQoSLevel(pod, map[string]string{})
		if err != nil {
			general.Infof("Failed to get qos level for pod uid: %s", pod.UID)
			if helper.PodIsDaemonSet(pod) {
				qos = katalystapiconsts.PodAnnotationQoSLevelSystemCores
				general.Infof("DaemonSet pod %s is considered as system_cores qos level", pod.UID)
			}
		}

		// narrow the declared qos level with the native kubernetes QoS class, and use the
		// effective level for both the qos level config and the pool name config, so that
		// a shared_cores container which is Guaranteed will not fall back to the shared pool.
		// BestEffort containers are allowed to reuse shared_cores config.
		nativeQoSClass := string(v1qos.GetPodQOS(pod))
		effectiveQoSLevel, tmoApplicable := TMOEffectiveQoSLevel(qos, nativeQoSClass)
		poolQoSLevel := qos
		if tmoApplicable {
			poolQoSLevel = effectiveQoSLevel
		}

		cpuEnhancement := tmo.conf.QoSConfiguration.GetQoSEnhancementKVs(pod, map[string]string{}, katalystapiconsts.PodAnnotationCPUEnhancementKey)
		poolName := commonstate.GetSpecifiedPoolName(poolQoSLevel, cpuEnhancement[katalystapiconsts.PodAnnotationCPUEnhancementCPUSet])
		general.Infof("Get pool name %s for pod uid: %s, declaredQoSLevel: %s, nativeQoSClass: %s, effectiveQoSLevel: %s, tmoApplicable: %v",
			poolName, pod.UID, qos, nativeQoSClass, effectiveQoSLevel, tmoApplicable)

		for _, containerStatus := range pod.Status.ContainerStatuses {
			containerInfo := &types.ContainerInfo{
				PodUID:         string(pod.UID),
				PodNamespace:   pod.Namespace,
				PodName:        pod.Name,
				ContainerName:  containerStatus.Name,
				Labels:         pod.Labels,
				Annotations:    pod.Annotations,
				QoSLevel:       qos,
				NativeQoSClass: nativeQoSClass,
			}
			// Key engines by pod UID so same-named pods in different namespaces cannot collide.
			podContainerName := native.GeneratePodContainerName(containerInfo.PodUID, containerInfo.ContainerName)
			podContainerNamesMap[podContainerName] = true
			engine, exist := tmo.containerTmoEngines[podContainerName]
			if exist {
				previous := engine.GetContainerInfo()
				// A changed identity or QoS must not inherit reclaim history from the old engine.
				exist = previous != nil && previous.PodUID == containerInfo.PodUID &&
					previous.PodNamespace == containerInfo.PodNamespace && previous.PodName == containerInfo.PodName &&
					previous.ContainerName == containerInfo.ContainerName && previous.QoSLevel == containerInfo.QoSLevel &&
					previous.NativeQoSClass == containerInfo.NativeQoSClass
			}
			if !exist {
				engine = NewTmoEngineInstance(containerInfo, tmo.metaServer, tmo.emitter, dynamicConf)
				tmo.containerTmoEngines[podContainerName] = engine
			} else {
				// Refresh mutable pod metadata while preserving this container's reclaim history.
				*engine.GetContainerInfo() = *containerInfo
			}
			// Rebuild configuration from current defaults on every round. Omitted QoS,
			// pool or service entries must not retain values from a previous round.
			engine.LoadConf(tmoconf.NewTMOConfigDetail(dynamicConf.DefaultConfigurations))

			// load QoSLevelConfig with the effective qos level, which narrows
			// shared_cores containers by their native kubernetes QoS class.
			if tmoApplicable && helper.IsValidQosLevel(effectiveQoSLevel) {
				if tmoConfigDetail, exist := dynamicConf.QoSLevelConfigs[katalystapiconsts.QoSLevel(effectiveQoSLevel)]; exist {
					tmo.containerTmoEngines[podContainerName].LoadConf(tmoConfigDetail)
					general.Infof("Load QosLevel %s TMO config for podContainerName %s, enableTMO: %v, enableSwap: %v, interval: %v, policy: %v",
						effectiveQoSLevel, podContainerName,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap,
						tmo.containerTmoEngines[podContainerName].GetConf().Interval,
						tmo.containerTmoEngines[podContainerName].GetConf().PolicyName)
				}
			}

			// PoolName Override QosLevel Config
			if poolName != commonstate.EmptyOwnerPoolName {
				if tmoConfigDetail, exist := dynamicConf.PoolNameConfigs[poolName]; exist {
					tmo.containerTmoEngines[podContainerName].LoadConf(tmoConfigDetail)
					general.Infof("Load Pool %s TMO config for podContainerName %s, enableTMO: %v, enableSwap: %v, interval: %v, policy: %v",
						poolName, podContainerName,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap,
						tmo.containerTmoEngines[podContainerName].GetConf().Interval,
						tmo.containerTmoEngines[podContainerName].GetConf().PolicyName)
				}
			} else {
				general.Infof("Pool name is empty for pod %s, skip load pool name config", pod.Name)
			}

			// Resolve reclaim eligibility now and enforce it after service configuration.
			enableReclaim, _ := helper.PodEnableReclaim(context.Background(), tmo.metaServer, containerInfo.PodUID, true)

			// load SPD conf if exists
			tmoIndicator := &v1alpha1.TransparentMemoryOffloadingIndicators{}
			isBaseline, err := tmo.metaServer.ServiceProfilingManager.ServiceExtendedIndicator(context.Background(), pod.ObjectMeta, tmoIndicator)
			if err != nil {
				general.Infof("Error occurred when load check baseline and load TransparentMemoryOffloadingIndicators, err : %v", err)
			} else if !isBaseline {
				tmoConfigDetail := tmo.containerTmoEngines[podContainerName].GetConf()
				if tmoIndicator.ConfigDetail != nil {
					tmoconf.ApplyTMOConfigDetail(tmoConfigDetail, *tmoIndicator.ConfigDetail)
					general.Infof("Load Service Level TMO config for podContainerName %s, enableTMO: %v, enableSwap: %v, interval: %v, policy: %v",
						podContainerName,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO,
						tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap,
						tmo.containerTmoEngines[podContainerName].GetConf().Interval,
						tmo.containerTmoEngines[podContainerName].GetConf().PolicyName)
				}
			}

			// disable TMO if the container is in TMO block list
			funcs := make(map[string]TMOBlockFn)
			tmoBlockFuncs.Range(func(key, value interface{}) bool {
				funcs[key.(string)] = value.(TMOBlockFn)
				return true
			})
			for tmoBlockFnName, tmoBlockFn := range funcs {
				if tmoBlockFn(containerInfo, tmo.extraConf, dynamicConf.BlockConfig) {
					tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO = false
					tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap = false
					general.Infof("container with podContainerName: %s is required to disable TMO by TMOBlockFn: %s", podContainerName, tmoBlockFnName)
				}
			}

			// Enforce eligibility after all overrides, including service-level configuration.
			if !tmoApplicable || !enableReclaim {
				tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO = false
				tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap = false
				general.Infof("Disable TMO for podContainerName: %s, tmoApplicable: %v, enableReclaim: %v",
					podContainerName, tmoApplicable, enableReclaim)
			}

			general.Infof("Final TMO configs for podContainerName: %v, enableTMO: %v, enableSwap: %v, interval: %v, policy: %v", podContainerName,
				tmo.containerTmoEngines[podContainerName].GetConf().EnableTMO,
				tmo.containerTmoEngines[podContainerName].GetConf().EnableSwap,
				tmo.containerTmoEngines[podContainerName].GetConf().Interval,
				tmo.containerTmoEngines[podContainerName].GetConf().PolicyName)
		}
	}

	// update tmo config for specified cgroup paths
	for cgpath, tmoConfigDetail := range tmo.conf.GetDynamicConfiguration().TransparentMemoryOffloadingConfiguration.CgroupConfigs {
		general.Infof("Load Cgroup TMO config for specific cgroup path %v", cgpath)
		if _, exist := tmo.cgpathTmoEngines[cgpath]; !exist {
			tmo.cgpathTmoEngines[cgpath] = NewTmoEngineInstance(cgpath, tmo.metaServer, tmo.emitter, tmo.conf.GetDynamicConfiguration().TransparentMemoryOffloadingConfiguration)
		}
		tmo.cgpathTmoEngines[cgpath].LoadConf(tmoConfigDetail)
		general.Infof("TMO configs for cgroup: %v, enableTMO: %v, enableSwap: %v, interval: %v, policy: %v", cgpath,
			tmoConfigDetail.EnableTMO, tmoConfigDetail.EnableSwap, tmoConfigDetail.Interval, tmoConfigDetail.PolicyName)
	}

	// delete tmo engines for not existed containers
	for podContainerName := range tmo.containerTmoEngines {
		_, exist := podContainerNamesMap[podContainerName]
		if !exist {
			delete(tmo.containerTmoEngines, podContainerName)
		}
	}

	// delete tmo engines for not existed cgroups
	for cgpath := range tmo.cgpathTmoEngines {
		if _, exist := tmo.conf.GetDynamicConfiguration().CgroupConfigs[cgpath]; !exist {
			delete(tmo.cgpathTmoEngines, cgpath)
		}
	}

	// calculate memory offloading size for each container
	for podContainerName, tmoEngine := range tmo.containerTmoEngines {
		tmoEngine.CalculateOffloadingTargetSize()
		general.InfoS("Calculate target offloading size", "podContainer", podContainerName,
			"result", general.FormatMemoryQuantity(tmoEngine.GetOffloadingTargetSize()))
	}

	// calculate memory offloading size for each cgroups
	for cgpath, tmoEngine := range tmo.cgpathTmoEngines {
		tmoEngine.CalculateOffloadingTargetSize()
		general.InfoS("Calculate target offloading size", "groupPath", cgpath,
			"result", general.FormatMemoryQuantity(tmoEngine.GetOffloadingTargetSize()))
	}
	return nil
}

func (tmo *transparentMemoryOffloading) GetAdvices() types.InternalMemoryCalculationResult {
	result := types.InternalMemoryCalculationResult{
		ContainerEntries: make([]types.ContainerMemoryAdvices, 0),
		ExtraEntries:     make([]types.ExtraMemoryAdvices, 0),
	}
	tmo.mutex.RLock()
	defer tmo.mutex.RUnlock()
	for _, tmoEngine := range tmo.containerTmoEngines {
		enableSwap := consts.ControlKnobOFF
		if tmoEngine.GetConf().EnableSwap {
			enableSwap = consts.ControlKnobON
		}

		entry := types.ContainerMemoryAdvices{
			PodUID:        tmoEngine.GetContainerInfo().PodUID,
			ContainerName: tmoEngine.GetContainerInfo().ContainerName,
			Values: map[string]string{
				string(memoryadvisor.ControlKnobKeySwapMax):          enableSwap,
				string(memoryadvisor.ControlKnowKeyMemoryOffloading): strconv.FormatInt(int64(tmoEngine.GetOffloadingTargetSize()), 10),
			},
		}
		result.ContainerEntries = append(result.ContainerEntries, entry)
	}

	for cgpath, tmoEngine := range tmo.cgpathTmoEngines {
		enableSwap := consts.ControlKnobOFF
		if tmoEngine.GetConf().EnableSwap {
			enableSwap = consts.ControlKnobON
		}
		relativePath, err := filepath.Rel(common.CgroupFSMountPoint, cgpath)
		if err != nil {
			continue
		}
		relativePath = "/" + relativePath
		entry := types.ExtraMemoryAdvices{
			CgroupPath: relativePath,
			Values: map[string]string{
				string(memoryadvisor.ControlKnobKeySwapMax):          enableSwap,
				string(memoryadvisor.ControlKnowKeyMemoryOffloading): strconv.FormatInt(int64(tmoEngine.GetOffloadingTargetSize()), 10),
			},
		}
		result.ExtraEntries = append(result.ExtraEntries, entry)
	}

	if !tmo.enableDyingMemcgReclaim {
		return result
	}

	cgroupPaths := make([]string, 0)
	onlineBurstableCgroupPath := path.Join(common.CgroupFSMountPoint, memoryadvisor.OnlineBurstableCgroupPath)
	cgroupPaths = append(cgroupPaths, onlineBurstableCgroupPath)

	// add offline-besteffort-* cgroup paths
	// traverse all paths
	directory := path.Join(common.CgroupFSMountPoint, memoryadvisor.KubePodsCgroupPath)
	readDir := tmo.readDir
	if readDir == nil {
		readDir = os.ReadDir
	}
	entries, err := readDir(directory)
	if err != nil {
		general.Infof("Failed to read directory %s: %v", directory, err)
		return result
	}

	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), memoryadvisor.OfflineBestEffortPrefix) {
			cgroupPaths = append(cgroupPaths, path.Join(directory, entry.Name()))
		}
	}

	general.Infof("DyingMemcg paths to be processed: %v", cgroupPaths)

	currentTime := time.Now()
	if tmo.lastDyingCGReclaimTime.IsZero() || currentTime.Sub(tmo.lastDyingCGReclaimTime) >= memoryadvisor.MemCgReclaimDefaultIntervalSeconds*time.Second {
		general.Infof("Trigger dying memcg reclaim for cgroup paths: %v after %v seconds", cgroupPaths, memoryadvisor.MemCgReclaimDefaultIntervalSeconds)

		tmo.lastDyingCGReclaimTime = currentTime
		// Note: trigger qrm-plugin
		for _, cgroupPath := range cgroupPaths {
			entry := types.ExtraMemoryAdvices{
				CgroupPath: cgroupPath,
				Values: map[string]string{
					string(memoryadvisor.ControlKnowKeyDyingMemcgReclaim): consts.ControlKnobON,
				},
			}
			result.ExtraEntries = append(result.ExtraEntries, entry)
		}
	}

	return result
}
