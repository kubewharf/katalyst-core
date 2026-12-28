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

package malachite

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	"github.com/kubewharf/katalyst-core/pkg/config/agent/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/consts"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/malachite/client"
	malachitetypes "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/provisioner/malachite/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
	utilmetric "github.com/kubewharf/katalyst-core/pkg/util/metric"
	"github.com/kubewharf/katalyst-core/pkg/util/reclaim"
)

const (
	metricsNamMalachiteUnHealthy              = "malachite_unhealthy"
	metricsNameMalachiteGetSystemStatusFailed = "malachite_get_system_status_failed"
	metricsNameMalachiteGetPodStatusFailed    = "malachite_get_pod_status_failed"

	// Typically, katalyst's metric component does sampling per 10s.
	defaultMetricUpdateInterval = 10.0

	pageShift = 12

	malachiteProvisionerHealthCheckName = "malachite_provisioner_sample"
	malachiteProvisionTolerationTime    = 15 * time.Second

	CpiFetchFreq = time.Second * 10
	window       = time.Second * 30
)

var Exp30s = 1 / math.Exp(float64(CpiFetchFreq)/float64(window))

// NewMalachiteMetricsProvisioner returns the default implementation of MetricsFetcher.
func NewMalachiteMetricsProvisioner(baseConf *global.BaseConfiguration, _ *metaserver.MetricConfiguration,
	emitter metrics.MetricEmitter, fetcher pod.PodFetcher, metricStore *utilmetric.MetricStore, machineInfo *machine.KatalystMachineInfo,
) types.MetricsProvisioner {
	return &MalachiteMetricsProvisioner{
		malachiteClient:    client.NewMalachiteClient(fetcher, emitter),
		podFetcher:         fetcher,
		metricStore:        metricStore,
		emitter:            emitter,
		baseConf:           baseConf,
		machineInfo:        machineInfo,
		pathExistsFn:       general.IsPathExists,
		isCgroup2UnifiedFn: common.CheckCgroup2UnifiedMode,
		reclaimPathsFn:     reclaim.AggregateAllCgroupPaths,
	}
}

type MalachiteMetricsProvisioner struct {
	metricStore     *utilmetric.MetricStore
	malachiteClient *client.MalachiteClient
	podFetcher      pod.PodFetcher
	cgroupStatFn    func(string) (os.FileInfo, error)
	baseConf        *global.BaseConfiguration
	emitter         metrics.MetricEmitter
	machineInfo     *machine.KatalystMachineInfo
	startOnce       sync.Once
	cpuToNumaMap    map[int]int

	// pathExistsFn overrides the on-host cgroupfs existence probe. Defaults to
	// general.IsPathExists; tests inject a fake so they don't need mockey.
	pathExistsFn func(string) bool
	// isCgroup2UnifiedFn overrides the cgroup v2 detection. Defaults to
	// common.CheckCgroup2UnifiedMode; tests inject a fake.
	isCgroup2UnifiedFn func() bool
	// reclaimPathsFn returns the aggregate reclaim cgroup paths. Defaults to
	// reclaim.AggregateAllCgroupPaths; tests inject a fake so parallel tests
	// don't see each other's registry entries.
	reclaimPathsFn func() []string
}

// SetPathExistsFnForTest overrides the cgroupfs existence probe. Test-only.
func (m *MalachiteMetricsProvisioner) SetPathExistsFnForTest(fn func(string) bool) {
	m.pathExistsFn = fn
}

// SetIsCgroup2UnifiedFnForTest overrides the cgroup v2 detection. Test-only.
func (m *MalachiteMetricsProvisioner) SetIsCgroup2UnifiedFnForTest(fn func() bool) {
	m.isCgroup2UnifiedFn = fn
}

// SetReclaimPathsFnForTest overrides the aggregate reclaim cgroup paths. Test-only.
func (m *MalachiteMetricsProvisioner) SetReclaimPathsFnForTest(fn func() []string) {
	m.reclaimPathsFn = fn
}

func (m *MalachiteMetricsProvisioner) Run(ctx context.Context) {
	m.startOnce.Do(func() {
		general.RegisterHeartbeatCheck(malachiteProvisionerHealthCheckName, malachiteProvisionTolerationTime,
			general.HealthzCheckStateNotReady, malachiteProvisionTolerationTime)
	})
	m.sample(ctx)
}

func (m *MalachiteMetricsProvisioner) sample(ctx context.Context) {
	klog.V(4).Infof("[malachite] heartbeat")

	if !m.checkMalachiteHealthy() {
		_ = general.UpdateHealthzState(malachiteProvisionerHealthCheckName, general.HealthzCheckStateNotReady, "malachite is not healthy")
		return
	}
	errList := make([]error, 0)

	// Update system data
	if err := m.updateSystemStats(); err != nil {
		errList = append(errList, err)
	}
	// Refresh whole-Pod targets before routing container collection. Failed
	// whole-Pod reads remain source-bound and never fall back to containers.
	if err := m.updatePodMetrics(ctx); err != nil {
		errList = append(errList, err)
	}
	if err := m.updatePodsCgroupData(ctx); err != nil {
		errList = append(errList, err)
	}
	// Update top level cgroup of kubepods
	if err := m.updateCgroupData(); err != nil {
		errList = append(errList, err)
	}
	_ = general.UpdateHealthzStateByError(malachiteProvisionerHealthCheckName, errors.NewAggregate(errList))
}

// checkMalachiteHealthy is to check whether malachite is healthy
func (m *MalachiteMetricsProvisioner) checkMalachiteHealthy() bool {
	_, err := m.malachiteClient.GetSystemComputeStats()
	if err != nil {
		klog.Errorf("[malachite] malachite is unhealthy: %v", err)
		_ = m.emitter.StoreInt64(metricsNamMalachiteUnHealthy, 1, metrics.MetricTypeNameRaw)
		return false
	}

	return true
}

// Get raw system stats by malachite sdk and set to metricStore
func (m *MalachiteMetricsProvisioner) updateSystemStats() error {
	errList := make([]error, 0)

	systemInfoData, err := m.malachiteClient.GetSystemInfoStats()
	if err != nil {
		// todo: append to errList after malachite core updates to newer version
		klog.Warningf("[malachite] get system info stats failed, err %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetSystemStatusFailed, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "kind", Val: "info"})
	} else {
		m.processSystemInfoData(systemInfoData)
	}

	systemComputeData, err := m.malachiteClient.GetSystemComputeStats()
	if err != nil {
		errList = append(errList, err)
		klog.Errorf("[malachite] get system compute stats failed, err %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetSystemStatusFailed, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "kind", Val: "compute"})
	} else {
		m.processSystemComputeData(systemComputeData)
		m.processSystemCPUComputeData(systemComputeData)
		m.processSystemNUMAComputeData(systemComputeData)
	}

	systemMemoryData, err := m.malachiteClient.GetSystemMemoryStats()
	if err != nil {
		errList = append(errList, err)
		klog.Errorf("[malachite] get system memory stats failed, err %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetSystemStatusFailed, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "kind", Val: "memory"})
	} else {
		m.processSystemMemoryData(systemMemoryData)
		m.processSystemNumaData(systemMemoryData, systemComputeData)
		m.processSystemExtFragData(systemMemoryData)
	}

	systemIOData, err := m.malachiteClient.GetSystemIOStats()
	if err != nil {
		errList = append(errList, err)
		klog.Errorf("[malachite] get system io stats failed, err %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetSystemStatusFailed, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "kind", Val: "io"})
	} else {
		m.processSystemIOData(systemIOData)
	}

	systemNetData, err := m.malachiteClient.GetSystemNetStats()
	if err != nil {
		errList = append(errList, err)
		klog.Errorf("[malachite] get system net stats failed, err %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetSystemStatusFailed, 1, metrics.MetricTypeNameCount,
			metrics.MetricTag{Key: "kind", Val: "net"})
	} else {
		m.processSystemNetData(systemNetData)
	}

	return errors.NewAggregate(errList)
}

func (m *MalachiteMetricsProvisioner) pathExists(absPath string) bool {
	if m.pathExistsFn != nil {
		return m.pathExistsFn(absPath)
	}
	return general.IsPathExists(absPath)
}

func (m *MalachiteMetricsProvisioner) getCgroupPaths() []string {
	cgroupPaths := []string{common.CgroupFsRootPathBurstable, common.CgroupFsRootPathBestEffort}

	reclaimPaths := m.reclaimPathsFn
	if reclaimPaths == nil {
		reclaimPaths = reclaim.AggregateAllCgroupPaths
	}
	cgroupPaths = append(cgroupPaths, reclaimPaths()...)

	for _, path := range m.baseConf.OptionalRelativeCgroupPaths {
		absPath := common.GetAbsCgroupPath(common.DefaultSelectedSubsys, path)
		if !m.pathExists(absPath) {
			general.Infof("cgroup path %v not existed, ignore it", path)
			continue
		}
		cgroupPaths = append(cgroupPaths, path)
	}

	for _, path := range m.baseConf.GeneralRelativeCgroupPaths {
		cgroupPaths = append(cgroupPaths, path)
	}

	dedupCgroupPaths := general.DedupStringSlice(cgroupPaths)
	return dedupCgroupPaths
}

func (m *MalachiteMetricsProvisioner) updateCgroupData() error {
	cgroupPaths := m.getCgroupPaths()
	errList := make([]error, 0)
	for _, path := range cgroupPaths {
		if !m.pathExists(common.GetAbsCgroupPath(common.DefaultSelectedSubsys, path)) {
			general.Warningf("cgroup path %v not existed, ignore it", path)
			continue
		}

		stats, err := m.malachiteClient.GetCgroupStats(path)
		if err != nil {
			errList = append(errList, err)
			general.Errorf("GetCgroupStats %v err %v", path, err)
			continue
		}
		m.processCgroupCPUData(path, stats)
		m.processCgroupMemoryData(path, stats)
		m.processCgroupBlkIOData(path, stats)
		m.processCgroupNetData(path, stats)
		m.processCgroupPerNumaMemoryData(path, stats)
	}

	return errors.NewAggregate(errList)
}

// Get raw cgroup data by malachite sdk and set container metrics to metricStore, GC not existed pod metrics
func (m *MalachiteMetricsProvisioner) updatePodsCgroupData(ctx context.Context) error {
	result, err := m.malachiteClient.GetAllPodContainersStats(ctx)
	if err != nil {
		general.Errorf("[malachite] GetAllPodContainersStats failed: %v", err)
		_ = m.emitter.StoreInt64(metricsNameMalachiteGetPodStatusFailed, 1, metrics.MetricTypeNameCount)
	}
	if result.PodUIDSet == nil {
		return err
	}

	for podUID, containerStats := range result.Stats {
		for containerName, cgStats := range containerStats {
			m.processContainerCPUData(podUID, containerName, cgStats)
			m.processContainerMemoryData(podUID, containerName, cgStats)
			m.processContainerBlkIOData(podUID, containerName, cgStats)
			m.processContainerNetData(podUID, containerName, cgStats)
			m.processContainerPerfData(podUID, containerName, cgStats)
			m.processContainerPerNumaMemoryData(podUID, containerName, cgStats)
		}
	}
	m.metricStore.GCPodsMetric(result.PodUIDSet)
	// Individual sample failures are logged above, not treated as readiness failures.
	return nil
}

func (m *MalachiteMetricsProvisioner) processSystemInfoData(systemInfoData *malachitetypes.SystemInfoData) {
	if systemInfoData == nil {
		return
	}
	m.metricStore.SetByStringIndex(consts.MetricInfoIsVM, systemInfoData.IsVM)
}

func (m *MalachiteMetricsProvisioner) processSystemComputeData(systemComputeData *malachitetypes.SystemComputeData) {
	if systemComputeData == nil {
		return
	}
	// todo, currently we only get a unified data for the whole system compute data
	updateTime := time.Unix(systemComputeData.UpdateTime, 0)

	cpu := systemComputeData.CPU
	m.metricStore.SetNodeMetric(consts.MetricCPUTotalSystem,
		utilmetric.MetricData{Value: float64(len(cpu)), Time: &updateTime})

	globalCPU := systemComputeData.GlobalCPU
	m.metricStore.SetNodeMetric(consts.MetricCPUUsageSystem,
		utilmetric.MetricData{Value: globalCPU.CPUUsage / 100 * float64(len(cpu)), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricCPUUsageRatioSystem,
		utilmetric.MetricData{Value: globalCPU.CPUUsage / 100, Time: &updateTime})

	load := systemComputeData.Load
	m.metricStore.SetNodeMetric(consts.MetricLoad1MinSystem,
		utilmetric.MetricData{Value: load.One, Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricLoad5MinSystem,
		utilmetric.MetricData{Value: load.Five, Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricLoad15MinSystem,
		utilmetric.MetricData{Value: load.Fifteen, Time: &updateTime})

	procsRunning := systemComputeData.ProcessStats.ProcessRunning
	m.metricStore.SetNodeMetric(consts.MetricProcsRunningSystem,
		utilmetric.MetricData{Value: float64(procsRunning), Time: &updateTime})
}

func (m *MalachiteMetricsProvisioner) processSystemMemoryData(systemMemoryData *malachitetypes.SystemMemoryData) {
	if systemMemoryData == nil {
		return
	}
	// todo, currently we only get a unified data for the whole system memory data
	updateTime := time.Unix(systemMemoryData.UpdateTime, 0)
	mem := systemMemoryData.System

	// updating on previous status
	prevMemKswapdStealMetric, _ := m.metricStore.GetNodeMetric(consts.MetricMemKswapdstealSystem)
	m.metricStore.SetNodeMetric(consts.MetricMemKswapdstealDeltaSystem,
		utilmetric.MetricData{Value: float64(mem.VmstatPgstealKswapd) - prevMemKswapdStealMetric.Value, Time: &updateTime})
	prevMemVmStatPgStealDirectMetric, _ := m.metricStore.GetNodeMetric(consts.MetricMemVmStatPgStealDirectSystem)
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgStealDirectDeltaSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgStealDirect) - prevMemVmStatPgStealDirectMetric.Value, Time: &updateTime})
	prevMemVmStatPgScanKswapdMetric, _ := m.metricStore.GetNodeMetric(consts.MetricMemVmStatPgScanKswapdSystem)
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgScanKswapdDeltaSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgScanKswapd) - prevMemVmStatPgScanKswapdMetric.Value, Time: &updateTime})
	prevMemVmStatPgScanDirectMetric, _ := m.metricStore.GetNodeMetric(consts.MetricMemVmStatPgScanDirectSystem)
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgScanDirectDeltaSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgScanDirect) - prevMemVmStatPgScanDirectMetric.Value, Time: &updateTime})

	// updating current status
	m.metricStore.SetNodeMetric(consts.MetricMemTotalSystem,
		utilmetric.MetricData{Value: float64(mem.MemTotal << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemUsedSystem,
		utilmetric.MetricData{Value: float64(mem.MemUsed << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemFreeSystem,
		utilmetric.MetricData{Value: float64(mem.MemFree << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemShmemSystem,
		utilmetric.MetricData{Value: float64(mem.MemShm << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemBufferSystem,
		utilmetric.MetricData{Value: float64(mem.MemBuffers << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemPageCacheSystem,
		utilmetric.MetricData{Value: float64(mem.MemPageCache << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemAvailableSystem,
		utilmetric.MetricData{Value: float64(mem.MemAvailable << 10), Time: &updateTime})

	m.metricStore.SetNodeMetric(consts.MetricMemActiveAnonSystem,
		utilmetric.MetricData{Value: float64(mem.MemActiveAnon << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemInactiveAnonSystem,
		utilmetric.MetricData{Value: float64(mem.MemInactiveAnon << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemActiveFileSystem,
		utilmetric.MetricData{Value: float64(mem.MemActiveFile << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemInactiveFileSystem,
		utilmetric.MetricData{Value: float64(mem.MemInactiveFile << 10), Time: &updateTime})

	m.metricStore.SetNodeMetric(consts.MetricMemDirtySystem,
		utilmetric.MetricData{Value: float64(mem.MemDirtyPageCache << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemWritebackSystem,
		utilmetric.MetricData{Value: float64(mem.MemWriteBackPageCache << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemKswapdstealSystem,
		utilmetric.MetricData{Value: float64(mem.VmstatPgstealKswapd), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgStealDirectSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgStealDirect), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgScanKswapdSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgScanKswapd), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatPgScanDirectSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatPgScanDirect), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemVmStatCompactStallSystem,
		utilmetric.MetricData{Value: float64(mem.VMStatCompactStall), Time: &updateTime})

	m.metricStore.SetNodeMetric(consts.MetricMemSwapTotalSystem,
		utilmetric.MetricData{Value: float64(mem.MemSwapTotal << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemSwapFreeSystem,
		utilmetric.MetricData{Value: float64(mem.MemSwapFree << 10), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemSlabReclaimableSystem,
		utilmetric.MetricData{Value: float64(mem.MemSlabReclaimable << 10), Time: &updateTime})

	m.metricStore.SetNodeMetric(consts.MetricMemScaleFactorSystem,
		utilmetric.MetricData{Value: float64(mem.VMWatermarkScaleFactor), Time: &updateTime})

	m.metricStore.SetNodeMetric(consts.MetricMemSockTCPSystem,
		utilmetric.MetricData{Value: float64(mem.MemSockTcp), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemSockTCPLimitSystem,
		utilmetric.MetricData{Value: float64(mem.MemSockTcpLimit), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemSockUDPSystem,
		utilmetric.MetricData{Value: float64(mem.MemSockUdp), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricMemSockUDPLimitSystem,
		utilmetric.MetricData{Value: float64(mem.MemSockUdpLimit), Time: &updateTime})
}

func (m *MalachiteMetricsProvisioner) processSystemIOData(systemIOData *malachitetypes.SystemIoData) {
	if systemIOData == nil {
		return
	}
	// todo, currently we only get a unified data for the whole system io data
	updateTime := time.Unix(systemIOData.UpdateTime, 0)

	// calculate rate of the metric, and tell the caller if it's a valid value.
	ioStatFunc := func(deviceName, metricName string, value float64) (float64, bool) {
		prevData, err := m.metricStore.GetDeviceMetric(deviceName, metricName)
		if err != nil || prevData.Time == nil {
			return 0, false
		}

		timestampDeltaInMill := updateTime.UnixMilli() - prevData.Time.UnixMilli()
		if timestampDeltaInMill == 0 {
			return prevData.Value, false
		}

		return (value - prevData.Value) / float64(timestampDeltaInMill), true
	}

	setStatMetricIfValid := func(deviceName, rawMetricName, metricName string, value, scale float64) {
		ioStatData, isValid := ioStatFunc(deviceName, rawMetricName, value)
		if !isValid {
			return
		}
		m.metricStore.SetDeviceMetric(deviceName, metricName,
			utilmetric.MetricData{
				Value: ioStatData * scale,
				Time:  &updateTime,
			})
	}

	for _, device := range systemIOData.DiskIo {
		setStatMetricIfValid(device.DeviceName, consts.MetricIOReadSystem, consts.MetricIOReadOpsSystem, float64(device.IoRead), 1000.0)
		setStatMetricIfValid(device.DeviceName, consts.MetricIOWriteSystem, consts.MetricIOWriteOpsSystem, float64(device.IoWrite), 1000.0)
		setStatMetricIfValid(device.DeviceName, consts.MetricIOBusySystem, consts.MetricIOBusyRateSystem, float64(device.IoBusy), 1.0)

		m.metricStore.SetDeviceMetric(device.DeviceName, consts.MetricIOReadSystem,
			utilmetric.MetricData{Value: float64(device.IoRead), Time: &updateTime})
		m.metricStore.SetDeviceMetric(device.DeviceName, consts.MetricIOWriteSystem,
			utilmetric.MetricData{Value: float64(device.IoWrite), Time: &updateTime})
		m.metricStore.SetDeviceMetric(device.DeviceName, consts.MetricIOBusySystem,
			utilmetric.MetricData{Value: float64(device.IoBusy), Time: &updateTime})

		diskType := consts.DiskTypeUnknown
		if device.DiskType == "HDD" {
			diskType = consts.DiskTypeHDD
		} else if device.DiskType == "SSD" {
			diskType = consts.DiskTypeSSD
		} else if device.DiskType == "NVME" {
			diskType = consts.DiskTypeNVME
		} else if device.DiskType == "VIRTIO" {
			diskType = consts.DiskTypeVIRTIO
		}
		m.metricStore.SetDeviceMetric(device.DeviceName, consts.MetricIODiskType,
			utilmetric.MetricData{Value: float64(diskType), Time: &updateTime})
		m.metricStore.SetDeviceMetric(device.DeviceName, consts.MetricIODiskWBTValue,
			utilmetric.MetricData{Value: float64(device.WBTValue), Time: &updateTime})
	}

	var zramOrigin, zramUsedTotal, zramCompr uint64
	for _, stat := range systemIOData.ZramStat {
		zramOrigin += stat.OrigDataSize
		zramUsedTotal += stat.MemUsedTotal
		zramCompr += stat.ComprDataSize
	}

	m.metricStore.SetNodeMetric(consts.MetricZramOriginDataSize, utilmetric.MetricData{Value: float64(zramOrigin), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricZramUsedTotal, utilmetric.MetricData{Value: float64(zramUsedTotal), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricZramComprDataSize, utilmetric.MetricData{Value: float64(zramCompr), Time: &updateTime})

	for _, disk := range systemIOData.DiskUsage {
		m.metricStore.SetDeviceMetric(disk.DeviceName, consts.MetricDiskTotal,
			utilmetric.MetricData{Value: float64(disk.Total), Time: &updateTime})
		m.metricStore.SetDeviceMetric(disk.DeviceName, consts.MetricDiskFree,
			utilmetric.MetricData{Value: float64(disk.Free), Time: &updateTime})
		m.metricStore.SetDeviceMetric(disk.DeviceName, consts.MetricDiskUsage,
			utilmetric.MetricData{Value: float64(disk.Usage), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processSystemNetData(systemNetData *malachitetypes.SystemNetworkData) {
	if systemNetData == nil {
		return
	}

	// todo, currently we only get a unified data for the whole system io data
	updateTime := time.Unix(systemNetData.UpdateTime, 0)

	m.metricStore.SetNodeMetric(consts.MetricNetTcpDelayedAcks,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPDelayAcks), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpOverflows,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPListenOverflows), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpDrops,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPListenDrops), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpAbort,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPAbortOnMemory), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpDrop,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPReqQFullDrop), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpRetran,
		utilmetric.MetricData{Value: systemNetData.TCP.TCPRetran, Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpRetranSegs,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPRetransSegs), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpRecvPackets,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPOutSegs), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetTcpCloseWait,
		utilmetric.MetricData{Value: float64(systemNetData.TCP.TCPCloseWait), Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricNetUpdateTime,
		utilmetric.MetricData{Value: float64(systemNetData.UpdateTime), Time: &updateTime})

	for _, device := range systemNetData.NetworkCard {
		// for now, we will only consider standard network interface
		// todo, may need to use configurations in the future to filter
		if !strings.HasPrefix(device.Name, "eth") {
			continue
		}

		errs := []error{}
		// setNetworkRateMetric will use metricStore.GetNetworkMetric to get previous round metric,
		// we should call setNetworkRateMetric before calling SetNetworkMetric
		errs = append(errs, m.setNetworkRateMetric(device.Name, consts.MetricNetTransmitBPS,
			consts.MetricNetTransmitBytes, float64(device.TransmitBytes), &updateTime))
		errs = append(errs, m.setNetworkRateMetric(device.Name, consts.MetricNetReceiveBPS,
			consts.MetricNetReceiveBytes, float64(device.ReceiveBytes), &updateTime))

		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveBytes,
			utilmetric.MetricData{Value: float64(device.ReceiveBytes), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceivePackets,
			utilmetric.MetricData{Value: float64(device.ReceivePackets), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveErrs,
			utilmetric.MetricData{Value: float64(device.ReceiveErrs), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveDrops,
			utilmetric.MetricData{Value: float64(device.ReceiveDrop), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveFIFO,
			utilmetric.MetricData{Value: float64(device.ReceiveFifo), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveFrame,
			utilmetric.MetricData{Value: float64(device.ReceiveFrame), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetReceiveCompressed,
			utilmetric.MetricData{Value: float64(device.ReceiveCompressed), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitMulticast,
			utilmetric.MetricData{Value: float64(device.ReceiveMulticast), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitBytes,
			utilmetric.MetricData{Value: float64(device.TransmitBytes), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitPackets,
			utilmetric.MetricData{Value: float64(device.TransmitPackets), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitErrs,
			utilmetric.MetricData{Value: float64(device.TransmitErrs), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitDrops,
			utilmetric.MetricData{Value: float64(device.TransmitDrop), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitFIFO,
			utilmetric.MetricData{Value: float64(device.TransmitFifo), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitColls,
			utilmetric.MetricData{Value: float64(device.TransmitColls), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitCarrier,
			utilmetric.MetricData{Value: float64(device.TransmitCarrier), Time: &updateTime})
		m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetTransmitCompressed,
			utilmetric.MetricData{Value: float64(device.TransmitCompressed), Time: &updateTime})

		if device.Speeds != nil {
			m.metricStore.SetNetworkMetric(device.Name, consts.MetricNetSpeed,
				utilmetric.MetricData{Value: float64(*device.Speeds), Time: &updateTime})
		}

		aggErrs := errors.NewAggregate(errs)

		if aggErrs != nil {
			general.Warningf("set network metrics for: %s got errors: %s", device.Name, aggErrs.Error())
		}
	}
}

func (m *MalachiteMetricsProvisioner) setNetworkRateMetric(deviceName,
	rateMetricName, valueMetricName string,
	curValue float64,
	curUpdateTime *time.Time,
) error {
	lastMetric, err := m.metricStore.GetNetworkMetric(deviceName, valueMetricName)
	if err != nil {
		return fmt.Errorf("get value metric: %s for %s failed with err: %v",
			valueMetricName, rateMetricName, err)
	}

	lastValue := lastMetric.Value
	lastUpdateTime := lastMetric.Time

	if curUpdateTime == nil || lastUpdateTime == nil || curUpdateTime.Unix() == 0 || lastUpdateTime.Unix() == 0 {
		return fmt.Errorf("nil curUpdateTime or lastUpdateTime for rateMetricName: %s", rateMetricName)
	}

	timeDeltaInSec := curUpdateTime.Sub(*lastUpdateTime).Seconds()

	if timeDeltaInSec <= 0 {
		return fmt.Errorf("invalid timeDelta: %.2f", timeDeltaInSec)
	}

	if (curValue > lastValue) && (curValue != 0) && (lastValue != 0) {
		m.metricStore.SetNetworkMetric(deviceName, rateMetricName,
			utilmetric.MetricData{Value: (curValue - lastValue) / timeDeltaInSec, Time: curUpdateTime})
	} else {
		return fmt.Errorf("invalid curValue: %.2f, lastValue: %.2f for rateMetricName: %s",
			curValue, lastValue, rateMetricName)
	}

	return nil
}

func (m *MalachiteMetricsProvisioner) processSystemNumaData(systemMemoryData *malachitetypes.SystemMemoryData, systemComputeData *malachitetypes.SystemComputeData) {
	// todo, currently we only get a unified data for the whole system memory data
	updateTime := time.Unix(systemMemoryData.UpdateTime, 0)

	if m.cpuToNumaMap == nil {
		cpuToNuma := make(map[int]int)
		for _, numaInfo := range systemMemoryData.Numa {
			for _, cpuID := range numaInfo.CPUList.Inner {
				cpuToNuma[cpuID] = numaInfo.ID
			}
		}
		m.cpuToNumaMap = cpuToNuma
	}

	cpuToNuma := make(map[int]int)
	numaCPUCount := make(map[int]int)
	for _, numaInfo := range systemMemoryData.Numa {
		numaCPUCount[numaInfo.ID] = len(numaInfo.CPUList.Inner)
		for _, cpuID := range numaInfo.CPUList.Inner {
			cpuToNuma[cpuID] = numaInfo.ID
		}
	}

	for _, numa := range systemMemoryData.Numa {
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemTotalNuma,
			utilmetric.MetricData{Value: float64(numa.MemTotal << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemUsedNuma,
			utilmetric.MetricData{Value: float64(numa.MemUsed << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemFreeNuma,
			utilmetric.MetricData{Value: float64(numa.MemFree << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemShmemNuma,
			utilmetric.MetricData{Value: float64(numa.MemShmem << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemAvailableNuma,
			utilmetric.MetricData{Value: float64(numa.MemAvailable << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemFilepageNuma,
			utilmetric.MetricData{Value: float64(numa.MemFilePages << 10), Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemInactiveFileNuma,
			utilmetric.MetricData{Value: float64(numa.MemInactiveFile << 10), Time: &updateTime})

		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemBandwidthNuma,
			utilmetric.MetricData{Value: numa.MemReadBandwidthMB/1024.0 + numa.MemWriteBandwidthMB/1024.0, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemBandwidthMaxNuma,
			utilmetric.MetricData{Value: numa.MemTheoryMaxBandwidthMB * 0.8 / 1024.0, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemBandwidthTheoryNuma,
			utilmetric.MetricData{Value: numa.MemTheoryMaxBandwidthMB / 1024.0, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemBandwidthReadNuma,
			utilmetric.MetricData{Value: numa.MemReadBandwidthMB / 1024.0, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemBandwidthWriteNuma,
			utilmetric.MetricData{Value: numa.MemWriteBandwidthMB / 1024.0, Time: &updateTime})

		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemLatencyReadNuma,
			utilmetric.MetricData{Value: numa.MemReadLatency, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemLatencyWriteNuma,
			utilmetric.MetricData{Value: numa.MemWriteLatency, Time: &updateTime})
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemAMDL3MissLatencyNuma,
			utilmetric.MetricData{Value: numa.AMDL3MissLatencyMax, Time: &updateTime})
	}

	numaCPUUsage := make(map[int]float64)
	numaCPUSchedWait := make(map[int]float64)
	numaCPUIOWaitRatio := make(map[int]float64)
	for _, cpuInfo := range systemComputeData.CPU {
		cpuID, err := strconv.Atoi(cpuInfo.Name[3:])
		if err != nil {
			klog.Errorf("[malachite] parse cpu name %v with err: %v", cpuInfo.Name, err)
			continue
		}
		numaCPUUsage[cpuToNuma[cpuID]] += cpuInfo.CPUUsage / 100
		numaCPUSchedWait[cpuToNuma[cpuID]] += cpuInfo.CPUSchedWait * 1000.0
		numaCPUIOWaitRatio[cpuToNuma[cpuID]] += cpuInfo.CPUIowaitRatio
	}

	for numaID, usage := range numaCPUUsage {
		m.metricStore.SetNumaMetric(numaID, consts.MetricCPUUsageNuma,
			utilmetric.MetricData{Value: usage, Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricCPUUsageNumaAvg,
			utilmetric.MetricData{Value: usage / float64(numaCPUCount[numaID]), Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricCPUSchedwaitNumaAvg,
			utilmetric.MetricData{Value: numaCPUSchedWait[numaID] / float64(numaCPUCount[numaID]), Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricCPUIOWaitRatioNumaAvg,
			utilmetric.MetricData{Value: numaCPUIOWaitRatio[numaID] / float64(numaCPUCount[numaID]), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processSystemExtFragData(systemMemoryData *malachitetypes.SystemMemoryData) {
	updateTime := time.Unix(systemMemoryData.UpdateTime, 0)

	for _, numa := range systemMemoryData.ExtFrag {
		m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemFragScoreNuma,
			utilmetric.MetricData{Value: float64(numa.MemFragScore), Time: &updateTime})

		// Derive high-order extfrag score (order 9~10) for THP tuning.
		// Only set this metric when all required orders are present.
		var score9, score10 *uint64
		for _, s := range numa.MemOrderScores {
			switch s.Order {
			case 9:
				v := s.Score
				score9 = &v
			case 10:
				v := s.Score
				score10 = &v
			}
		}
		if score9 != nil && score10 != nil {
			m.metricStore.SetNumaMetric(numa.ID, consts.MetricMemFragHighOrderScoreNuma,
				utilmetric.MetricData{Value: (float64(*score9) + float64(*score10)) / 2.0, Time: &updateTime})
		}
	}
}

func (m *MalachiteMetricsProvisioner) processSystemCPUComputeData(systemComputeData *malachitetypes.SystemComputeData) {
	// todo, currently we only get a unified data for the whole system compute data
	updateTime := time.Unix(systemComputeData.UpdateTime, 0)
	if len(systemComputeData.CPUCodeName) > 0 {
		m.metricStore.SetByStringIndex(consts.MetricCPUCodeName, systemComputeData.CPUCodeName)
	}
	var cpiTotal, cpiCount float64
	// livingCPUSet tracks every cpuID successfully observed in this snapshot.
	// processSystemCPUComputeData is only reached on the success path of
	// updateSystemStats (GetSystemComputeStats returned no error), so this set
	// is an authoritative snapshot-valid result and we may GC against it.
	livingCPUSet := make(map[int]bool)
	for _, cpu := range systemComputeData.CPU {
		cpuID, err := strconv.Atoi(cpu.Name[3:])
		if err != nil {
			klog.Errorf("[malachite] parse cpu name %v with err: %v", cpu.Name, err)
			continue
		}
		livingCPUSet[cpuID] = true

		// todo it's kind of confusing but the `cpu-usage` in `system-level` actually represents `ratio`,
		//  we will always rename metric in local store to replenish `ratio` to avoid ambiguity.
		m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUUsageRatio,
			utilmetric.MetricData{Value: cpu.CPUUsage / 100.0, Time: &updateTime})
		m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUSchedwait,
			utilmetric.MetricData{Value: cpu.CPUSchedWait * 1000, Time: &updateTime})
		m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUIOWaitRatio,
			utilmetric.MetricData{Value: cpu.CPUIowaitRatio, Time: &updateTime})
		m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUIrqRatio,
			utilmetric.MetricData{Value: cpu.CPUIrqRatio, Time: &updateTime})

		if cpu.CpiData != nil {
			m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUCPI,
				utilmetric.MetricData{Value: cpu.CpiData.Cpi, Time: &updateTime})
			m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUCycles,
				utilmetric.MetricData{Value: cpu.CpiData.Cycles, Time: &updateTime})
			m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUInstructions,
				utilmetric.MetricData{Value: cpu.CpiData.Instructions, Time: &updateTime})
			m.metricStore.SetCPUMetric(cpuID, consts.MetricCPUL3Misses,
				utilmetric.MetricData{Value: cpu.CpiData.L3Misses, Time: &updateTime})
			cpiTotal += cpu.CpiData.Cpi
			cpiCount += 1
		} else {
			// perf counters are unavailable for this cpu this cycle. Clear any
			// values left over from a previous cycle so consumers do not read
			// stale CPI/cycles/instructions/L3-misses.
			m.metricStore.DeleteCPUMetric(cpuID, consts.MetricCPUCPI)
			m.metricStore.DeleteCPUMetric(cpuID, consts.MetricCPUCycles)
			m.metricStore.DeleteCPUMetric(cpuID, consts.MetricCPUInstructions)
			m.metricStore.DeleteCPUMetric(cpuID, consts.MetricCPUL3Misses)
		}
	}

	// GC the whole per-CPU subtree of any cpuID absent from this successful
	// snapshot. Runs only on the success path, so a failed fetch preserves the
	// previous values instead of wiping them. An empty livingCPUSet is a valid
	// empty snapshot and is passed through unchanged.
	m.metricStore.GCCPUMetric(livingCPUSet)

	m.metricStore.SetNodeMetric(consts.MetricCPUUsageRatio,
		utilmetric.MetricData{Value: systemComputeData.GlobalCPU.CPUUsage / 100.0, Time: &updateTime})
	m.metricStore.SetNodeMetric(consts.MetricCPUSysUsageRatio,
		utilmetric.MetricData{Value: systemComputeData.GlobalCPU.CPUSysUsage / 100.0, Time: &updateTime})

	if cpiCount > 0 {
		m.metricStore.SetNodeMetric(consts.MetricCPIAvgSystem,
			utilmetric.MetricData{Value: cpiTotal / cpiCount, Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processSystemNUMAComputeData(systemComputeData *malachitetypes.SystemComputeData) {
	if systemComputeData == nil {
		return
	}
	// Get current and previous L3 cache monitoring data
	curL3Mon := systemComputeData.L3Mon
	oldL3Mon, ok := m.metricStore.GetByStringIndex(consts.MetricL3MonNuma).(malachitetypes.L3Monitor)
	if !ok {
		// No previous data, set current data directly
		m.metricStore.SetByStringIndex(consts.MetricL3MonNuma, curL3Mon)
		return
	}
	m.metricStore.SetByStringIndex(consts.MetricL3MonNuma, curL3Mon)

	// Only process if new data is available
	if curL3Mon.UpdateTime <= oldL3Mon.UpdateTime {
		return
	}
	timeinterval := uint64(curL3Mon.UpdateTime - oldL3Mon.UpdateTime)
	// Get previous per-L3 bandwidth stats, or initialize
	l3CacheBandwidthStats := make(map[int]malachitetypes.L3CacheBytesPS)
	oldL3CacheBandwidthStats, ok := m.metricStore.GetByStringIndex(consts.MetricL3MbmTotalPs).(map[int]malachitetypes.L3CacheBytesPS)
	if !ok {
		m.metricStore.SetByStringIndex(consts.MetricL3MbmTotalPs, l3CacheBandwidthStats)
	}

	for _, l3Cache := range curL3Mon.L3Mon {
		// Find previous stats for this L3 cache ID
		oldL3Cache := findOldL3Cache(&oldL3Mon, l3Cache.ID)
		if oldL3Cache == nil {
			continue
		}

		// Calculate bandwidth deltas
		totalBytesPS := calcBytesPerSec(l3Cache.MbmTotalBytes, oldL3Cache.MbmTotalBytes, timeinterval)
		localBytesPS := calcBytesPerSec(l3Cache.MbmLocalBytes, oldL3Cache.MbmLocalBytes, timeinterval)

		var numaID int
		var maxBytesPS uint64
		if stats, exists := oldL3CacheBandwidthStats[l3Cache.ID]; !exists {
			numaID, maxBytesPS = getNumaAndMaxBandwidth(l3Cache.ID, systemComputeData.CPUCodeName)
		} else {
			numaID = stats.NumaID
			maxBytesPS = stats.MBMMaxBytesPS
			// Clamp overflow if needed
			totalBytesPS = clampMBMDelta(totalBytesPS, stats.MbmTotalBytesPS, oldL3Cache.MbmTotalBytes, consts.MaxMBMDiff, consts.MaxMBMStep)
			localBytesPS = clampMBMDelta(localBytesPS, stats.MbmLocalBytesPS, oldL3Cache.MbmLocalBytes, consts.MaxMBMDiff, consts.MaxMBMStep)
		}
		// Sanity check: skip if values are unreasonable
		if (localBytesPS > maxBytesPS) || (totalBytesPS > 2*maxBytesPS) {
			continue
		}
		// Store per-L3 bandwidth stats
		l3CacheBandwidthStats[l3Cache.ID] = malachitetypes.L3CacheBytesPS{
			NumaID:           numaID,
			MbmTotalBytesPS:  totalBytesPS,
			MbmLocalBytesPS:  localBytesPS,
			MbmVictimBytesPS: oldL3Cache.MbmVictimBytesPerSec,
			MBMMaxBytesPS:    maxBytesPS,
		}
	}
	m.metricStore.SetByStringIndex(consts.MetricL3MbmTotalPs, l3CacheBandwidthStats)
	// Aggregate NUMA bandwidth stats
	numaBandwidthStats := aggregateNUMABytesPS(l3CacheBandwidthStats, systemComputeData.CPUCodeName)
	updateTime := time.Unix(curL3Mon.UpdateTime, 0)
	for numaID, stats := range numaBandwidthStats {
		m.metricStore.SetNumaMetric(numaID, consts.MetricTotalPsMemBandwidthNuma, utilmetric.MetricData{Value: float64(stats.MbmTotalBytesPS), Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricLocalPsMemBandwidthNuma, utilmetric.MetricData{Value: float64(stats.MbmLocalBytesPS), Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricVictimPsMemBandwidthNuma, utilmetric.MetricData{Value: float64(stats.MbmVictimBytesPS), Time: &updateTime})
		m.metricStore.SetNumaMetric(numaID, consts.MetricMBMMaxBytesPSNuma, utilmetric.MetricData{Value: float64(stats.MBMMaxBytesPS), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processCgroupCPUData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	processor := cgroupMetricProcessor{writer: m.metricStore}
	processor.processCgroupCPUScalarData(cgroupPath, cgStats)
	m.processCgroupPerNumaCPUData(cgroupPath, cgStats)
}

func (m *cgroupMetricProcessor) processCgroupCPUScalarData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Cpu != nil {
		cpu := cgStats.V1.Cpu
		updateTime := time.Unix(cgStats.V1.Cpu.UpdateTime, 0)

		// todo it's kind of confusing but the `cpu-usage-ratio` in `cgroup-level` actually represents `actual cores`,
		//  we will always rename metric in local store to eliminate `ratio` to avoid ambiguity.
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPULimitCgroup, utilmetric.MetricData{Value: float64(cpu.CfsQuotaUs) / float64(cpu.CfsPeriodUs), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: cpu.CPUUsageRatio, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageUserCgroup, utilmetric.MetricData{Value: cpu.CPUUserUsageRatio, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageSysCgroup, utilmetric.MetricData{Value: cpu.CPUSysUsageRatio, Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUShareCgroup, utilmetric.MetricData{Value: float64(cpu.CPUShares), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: float64(cpu.CfsQuotaUs), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: float64(cpu.CfsPeriodUs), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrThrottledCgroup, utilmetric.MetricData{Value: float64(cpu.CPUNrThrottled), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUThrottledPeriodCgroup, utilmetric.MetricData{Value: float64(cpu.CPUNrPeriods), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUThrottledTimeCgroup, utilmetric.MetricData{Value: float64(cpu.CPUThrottledTime / 1000), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrRunnableCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrRunning), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrUninterruptibleCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrUninterruptible), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrIOWaitCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrIoWait), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad1MinCgroup, utilmetric.MetricData{Value: cpu.Load.One, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad5MinCgroup, utilmetric.MetricData{Value: cpu.Load.Five, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad15MinCgroup, utilmetric.MetricData{Value: cpu.Load.Fifteen, Time: &updateTime})
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Cpu != nil {
		cpu := cgStats.V2.Cpu
		updateTime := time.Unix(cgStats.V2.Cpu.UpdateTime, 0)

		// todo it's kind of confusing but the `cpu-usage-ratio` in `cgroup-level` actually represents `actual cores`,
		//  we will always rename metric in local store to eliminate `ratio` to avoid ambiguity.
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageCgroup, utilmetric.MetricData{Value: cpu.CPUUsageRatio, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageUserCgroup, utilmetric.MetricData{Value: cpu.CPUUserUsageRatio, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUUsageSysCgroup, utilmetric.MetricData{Value: cpu.CPUSysUsageRatio, Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrRunnableCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrRunning), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrUninterruptibleCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrUninterruptible), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUNrIOWaitCgroup, utilmetric.MetricData{Value: float64(cpu.TaskNrIoWait), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad1MinCgroup, utilmetric.MetricData{Value: cpu.Load.One, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad5MinCgroup, utilmetric.MetricData{Value: cpu.Load.Five, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricLoad15MinCgroup, utilmetric.MetricData{Value: cpu.Load.Fifteen, Time: &updateTime})

		quota := float64(cpu.Max)
		if cpu.Max == math.MaxUint64 {
			quota = -1
		}
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUQuotaCgroup, utilmetric.MetricData{Value: quota, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricCPUPeriodCgroup, utilmetric.MetricData{Value: float64(cpu.MaxPeriod), Time: &updateTime})
	}
}

// NUMA CPU rates use the static cgroup store's previous counters. Whole-workload
// samples call only the scalar processor and cannot consume this path-only history.
func (m *MalachiteMetricsProvisioner) processCgroupPerNumaCPUData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil || m.cpuToNumaMap == nil {
		return
	}
	var (
		perCPUUsage []uint64
		updateTime  time.Time
	)
	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Cpu != nil {
		perCPUUsage = cgStats.V1.Cpu.PercpuUsage
		updateTime = time.Unix(cgStats.V1.Cpu.UpdateTime, 0)
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Cpu != nil {
		perCPUUsage = cgStats.V2.Cpu.PercpuUsage
		updateTime = time.Unix(cgStats.V2.Cpu.UpdateTime, 0)
	} else {
		return
	}
	numaCPUUsage := make(map[int]uint64)
	for cpuID, usage := range perCPUUsage {
		numaID := m.cpuToNumaMap[cpuID]
		numaCPUUsage[numaID] += usage
	}
	for numaID, usage := range numaCPUUsage {
		numaCPUUsageOld, err := m.metricStore.GetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsCPUUsageCountNUMAContainer)
		if err == nil && numaCPUUsageOld.Time.Before(updateTime) {
			rate := (float64(usage) - numaCPUUsageOld.Value) / updateTime.Sub(*numaCPUUsageOld.Time).Seconds() / 1000000000
			m.metricStore.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsCPUUsageNUMAContainer, utilmetric.MetricData{Value: rate, Time: &updateTime})
		}

		m.metricStore.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsCPUUsageCountNUMAContainer,
			utilmetric.MetricData{Value: float64(usage), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processCgroupMemoryData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	processor := cgroupMetricProcessor{writer: m.metricStore}
	processor.processCgroupMemoryData(cgroupPath, cgStats)
}

func (m *cgroupMetricProcessor) processCgroupMemoryData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Memory != nil {
		mem := cgStats.V1.Memory
		updateTime := time.Unix(cgStats.V1.Memory.UpdateTime, 0)

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemSwapCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalSwap)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemLimitCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.MemoryLimitInBytes)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemUsageCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.MemoryUsageInBytes)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemUsageUserCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.MemoryLimitInBytes - mem.KernMemoryUsageInBytes)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemUsageSysCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.KernMemoryUsageInBytes)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemRssCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalRss)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemCacheCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalCache)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemShmemCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalShmem)})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemDirtyCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalDirty)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemWritebackCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalWriteback)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgfaultCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalPgfault)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgmajfaultCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalPgmajfault)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemAllocstallCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.TotalAllocstall)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemKswapdstealCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.KswapdSteal)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemActiveAnonCgroup, utilmetric.MetricData{Value: float64(mem.TotalActiveAnon), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemInactiveAnonCgroup, utilmetric.MetricData{Value: float64(mem.TotalInactiveAnon), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemActiveFileCgroup, utilmetric.MetricData{Value: float64(mem.TotalActiveFile), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemInactiveFileCgroup, utilmetric.MetricData{Value: float64(mem.TotalInactiveFile), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemOomCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.BpfMemStat.OomCnt)})
		// m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemScaleFactorCgroup, utilmetric.MetricData{Time: &updateTime, Value: general.UIntPointerToFloat64(mem.WatermarkScaleFactor)})
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Memory != nil {
		mem := cgStats.V2.Memory
		updateTime := time.Unix(cgStats.V2.Memory.UpdateTime, 0)
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemSwapCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(mem.SwapCurrent)})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemLimitCgroup, utilmetric.MetricData{Value: float64(mem.Max), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemUsageCgroup, utilmetric.MetricData{Value: float64(mem.MemoryUsageInBytes), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemRssCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Anon), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemCacheCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.File), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemShmemCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Shmem), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgfaultCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Pgfault), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgmajfaultCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Pgmajfault), Time: &updateTime})

		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemOomCgroup, utilmetric.MetricData{Value: float64(mem.BpfMemStat.OomCnt), Time: &updateTime})
		// m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemScaleFactorCgroup, utilmetric.MetricData{Value: general.UInt64PointerToFloat64(mem.WatermarkScaleFactor), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgstealCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Pgsteal), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPgscanCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.Pgscan), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemWorkingsetRefaultCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetRefault), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemWorkingsetActivateCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetActivate), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemPsiAvg60Cgroup, utilmetric.MetricData{Value: mem.MemPressure.Some.Avg60, Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemActiveAnonCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.ActiveAnon), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemInactiveAnonCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.InactiveAnon), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemActiveFileCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.ActiveFile), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemInactiveFileCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.InactiveFile), Time: &updateTime})
		m.writer.SetCgroupMetric(cgroupPath, consts.MetricMemMappedCgroup, utilmetric.MetricData{Value: float64(mem.MemStats.FileMapped), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processCgroupBlkIOData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Blkio != nil {
		updateTime := time.Unix(cgStats.V1.Blkio.UpdateTime, 0)

		io := cgStats.V1.Blkio
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioReadIopsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsRead - io.OldBpfFsData.FsRead)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioWriteIopsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsWrite - io.OldBpfFsData.FsWrite)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioReadBpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsReadBytes - io.OldBpfFsData.FsReadBytes)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioWriteBpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsWriteBytes - io.OldBpfFsData.FsWriteBytes)})
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Blkio != nil {
		io := cgStats.V2.Blkio
		updateTime := time.Unix(cgStats.V2.Blkio.UpdateTime, 0)

		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioReadIopsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsRead - io.OldBpfFsData.FsRead)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioWriteIopsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsWrite - io.OldBpfFsData.FsWrite)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioReadBpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsReadBytes - io.OldBpfFsData.FsReadBytes)})
		m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricBlkioWriteBpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(io.BpfFsData.FsWriteBytes - io.OldBpfFsData.FsWriteBytes)})
	}
}

func (m *MalachiteMetricsProvisioner) processCgroupNetData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}
	var net *malachitetypes.NetClsCgData
	if cgStats.CgroupType == "V1" && cgStats.V1 != nil {
		net = cgStats.V1.NetCls
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil {
		net = cgStats.V2.NetCls
	}
	if net == nil {
		return
	}
	updateTime := time.Unix(net.UpdateTime, 0)
	m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricNetTcpSendByteCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(net.BpfNetData.NetTCPTxBytes - net.OldBpfNetData.NetTCPTxBytes)})
	m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricNetTcpSendPpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(net.BpfNetData.NetTCPTx - net.OldBpfNetData.NetTCPTx)})
	m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricNetTcpRecvByteCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(net.BpfNetData.NetTCPRxBytes - net.OldBpfNetData.NetTCPRxBytes)})
	m.metricStore.SetCgroupMetric(cgroupPath, consts.MetricNetTcpRecvPpsCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(net.BpfNetData.NetTCPRx - net.OldBpfNetData.NetTCPRx)})
}

func (m *MalachiteMetricsProvisioner) processCgroupPerNumaMemoryData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	processor := cgroupMetricProcessor{writer: m.metricStore}
	processor.processCgroupPerNumaMemoryData(cgroupPath, cgStats)
}

func (m *cgroupMetricProcessor) processCgroupPerNumaMemoryData(cgroupPath string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Memory != nil {
		numaStats := cgStats.V1.Memory.NumaStats
		updateTime := time.Unix(cgStats.V1.Memory.UpdateTime, 0)

		for _, data := range numaStats {
			numaIDStr := strings.TrimPrefix(data.NumaName, "N")
			numaID, err := strconv.Atoi(numaIDStr)
			if err != nil {
				klog.ErrorS(err, "failed to parse numa", "str", numaIDStr)
				continue
			}
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemTotalPerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(data.HierarchicalTotal << pageShift)})
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemFilePerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(data.HierarchicalFile << pageShift)})
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemAnonPerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(data.HierarchicalAnon << pageShift)})
		}
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Memory != nil {
		numaStats := cgStats.V2.Memory.MemNumaStats
		updateTime := time.Unix(cgStats.V2.Memory.UpdateTime, 0)

		for numa, data := range numaStats {
			numaIDStr := strings.TrimPrefix(numa, "N")
			numaID, err := strconv.Atoi(numaIDStr)
			if err != nil {
				klog.ErrorS(err, "failed to parse numaIDStr", "str", numaIDStr)
				continue
			}
			total := data.Anon + data.File + data.Unevictable
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemTotalPerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(total)})
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemFilePerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(data.File)})
			m.writer.SetCgroupNumaMetric(cgroupPath, numaID, consts.MetricsMemAnonPerNumaCgroup, utilmetric.MetricData{Time: &updateTime, Value: float64(data.Anon)})
		}
	}
}

func (m *MalachiteMetricsProvisioner) processContainerCPUData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	var (
		metricLastUpdateTime, _ = m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricCPUUpdateTimeContainer)
		cyclesOld, _            = m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricCPUCyclesContainer)
		instructionsOld, _      = m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricCPUInstructionsContainer)
	)
	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Cpu != nil {
		m.processContainerMemBandwidth(podUID, containerName, cgStats, metricLastUpdateTime.Value)
		m.processContainerCPURelevantRate(podUID, containerName, cgStats, metricLastUpdateTime.Value)
		cpu := cgStats.V1.Cpu
		updateTime := time.Unix(cgStats.V1.Cpu.UpdateTime, 0)

		// todo it's kind of confusing but the `cpu-usage-ratio` in `cgroup-level` actually represents `actual cores`,
		//  we will always rename metric in local store to eliminate `ratio` to avoid ambiguity.
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPULimitContainer,
			utilmetric.MetricData{Value: float64(cpu.CfsQuotaUs) / float64(cpu.CfsPeriodUs), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageContainer,
			utilmetric.MetricData{Value: cpu.CPUUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageUserContainer,
			utilmetric.MetricData{Value: cpu.CPUUserUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageSysContainer,
			utilmetric.MetricData{Value: cpu.CPUSysUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageRatioContainer,
			utilmetric.MetricData{Value: cpu.CPUUsageRatio / (float64(cpu.CfsQuotaUs) / float64(cpu.CfsPeriodUs)), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUShareContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUShares), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUQuotaContainer,
			utilmetric.MetricData{Value: float64(cpu.CfsQuotaUs), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUPeriodContainer,
			utilmetric.MetricData{Value: float64(cpu.CfsPeriodUs), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrThrottledContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUNrThrottled), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrPeriodContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUNrPeriods), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUThrottledTimeContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUThrottledTime / 1000), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrRunnableContainer,
			utilmetric.MetricData{Value: float64(cpu.TaskNrRunning), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrUninterruptibleContainer,
			utilmetric.MetricData{Value: float64(cpu.TaskNrUninterruptible), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrIOWaitContainer,
			utilmetric.MetricData{Value: float64(cpu.TaskNrIoWait), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad1MinContainer,
			utilmetric.MetricData{Value: cpu.Load.One, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad5MinContainer,
			utilmetric.MetricData{Value: cpu.Load.Five, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad15MinContainer,
			utilmetric.MetricData{Value: cpu.Load.Fifteen, Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricOCRReadDRAMsContainer,
			utilmetric.MetricData{Value: float64(cpu.OcrReadDrams), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricIMCWriteContainer,
			utilmetric.MetricData{Value: float64(cpu.ImcWrites), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricStoreAllInsContainer,
			utilmetric.MetricData{Value: float64(cpu.StoreAllIns), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricStoreInsContainer,
			utilmetric.MetricData{Value: float64(cpu.StoreIns), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(cpu.UpdateTime), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUCyclesContainer,
			utilmetric.MetricData{Value: float64(cpu.Cycles), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUInstructionsContainer,
			utilmetric.MetricData{Value: float64(cpu.Instructions), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPULoadRunnableContainer,
			utilmetric.MetricData{Value: cpu.Load.RunnableOne, Time: &updateTime})
		// L3Misses is similar to OcrReadDrams
		if cpu.L3Misses > 0 {
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUL3CacheMissContainer,
				utilmetric.MetricData{Value: float64(cpu.L3Misses), Time: &updateTime})
		} else if cpu.OcrReadDrams > 0 {
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUL3CacheMissContainer,
				utilmetric.MetricData{Value: float64(cpu.OcrReadDrams), Time: &updateTime})
		}

		if cyclesOld.Value > 0 && instructionsOld.Value > 0 {
			instructionDiff := float64(cpu.Instructions) - instructionsOld.Value
			if instructionDiff > 0 {
				cpi := (float64(cpu.Cycles) - cyclesOld.Value) / instructionDiff

				// exponential weighted moving average
				lastData, err := m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricCPUCPIContainer)
				if err == nil && !lastData.Time.Equal(updateTime) {
					// newCPI = oldCPI * exp + CPI * (1 - exp)
					cpi = lastData.Value*Exp30s + cpi*(1-Exp30s)
				}

				m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUCPIContainer,
					utilmetric.MetricData{Value: cpi, Time: &updateTime})
			}
		}

		if m.cpuToNumaMap == nil {
			return
		}
		numaCPUUsage := make(map[int]uint64)
		for cpuID, usage := range cpu.PercpuUsage {
			numaID := m.cpuToNumaMap[cpuID]
			numaCPUUsage[numaID] += usage
		}
		for numaID, usage := range numaCPUUsage {
			numaCPUUsageOld, err := m.metricStore.GetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageCountNUMAContainer)
			if err == nil && numaCPUUsageOld.Time.Before(updateTime) {
				rate := (float64(usage) - numaCPUUsageOld.Value) / updateTime.Sub(*numaCPUUsageOld.Time).Seconds() / 1000000000
				m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageNUMAContainer, utilmetric.MetricData{Value: rate, Time: &updateTime})
			}

			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageCountNUMAContainer,
				utilmetric.MetricData{Value: float64(usage), Time: &updateTime})
		}
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Cpu != nil {
		m.processContainerMemBandwidth(podUID, containerName, cgStats, metricLastUpdateTime.Value)
		m.processContainerCPURelevantRate(podUID, containerName, cgStats, metricLastUpdateTime.Value)
		cpu := cgStats.V2.Cpu
		updateTime := time.Unix(cgStats.V2.Cpu.UpdateTime, 0)
		// todo it's kind of confusing but the `cpu-usage-ratio` in `cgroup-level` actually represents `actual cores`,
		//  we will always rename metric in local store to eliminate `ratio` to avoid ambiguity.
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageContainer,
			utilmetric.MetricData{Value: cpu.CPUUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageUserContainer,
			utilmetric.MetricData{Value: cpu.CPUUserUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageSysContainer,
			utilmetric.MetricData{Value: cpu.CPUSysUsageRatio, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUsageRatioContainer,
			utilmetric.MetricData{Value: cpu.CPUUsageRatio / (float64(cpu.Max) / float64(cpu.MaxPeriod)), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUShareContainer,
			utilmetric.MetricData{Value: float64(cpu.Weight), Time: &updateTime})

		var cpuQuota float64
		if cpu.Max == math.MaxUint64 {
			cpuQuota = -1
		} else {
			cpuQuota = float64(cpu.Max)
		}
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUQuotaContainer,
			utilmetric.MetricData{Value: cpuQuota, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUPeriodContainer,
			utilmetric.MetricData{Value: float64(cpu.MaxPeriod), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUThrottledTimeContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUStats.ThrottledUsec), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrThrottledContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUStats.NrThrottled), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrPeriodContainer,
			utilmetric.MetricData{Value: float64(cpu.CPUStats.NrPeriods), Time: &updateTime})

		// todo: Currently, in cgroup v2, we cannot get cgroup-level runnable tasks directly from Malachite.
		//  This is because Malachite only provides container-level runnable tasks, which do not include the tasks in sub-cgroups.
		//  So we now only enable reporting cgroup-level runnable tasks metrics in cgroup v2 when all containers have no sub-cgroups.
		if !m.baseConf.DisableCGroupV2TaskLoadMetrics {
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrRunnableContainer,
				utilmetric.MetricData{Value: float64(cpu.TaskNrRunning), Time: &updateTime})
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrUninterruptibleContainer,
				utilmetric.MetricData{Value: float64(cpu.TaskNrUninterruptible), Time: &updateTime})
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUNrIOWaitContainer,
				utilmetric.MetricData{Value: float64(cpu.TaskNrIoWait), Time: &updateTime})
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad1MinContainer,
				utilmetric.MetricData{Value: cpu.Load.One, Time: &updateTime})
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad5MinContainer,
				utilmetric.MetricData{Value: cpu.Load.Five, Time: &updateTime})
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricLoad15MinContainer,
				utilmetric.MetricData{Value: cpu.Load.Fifteen, Time: &updateTime})
		}

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricOCRReadDRAMsContainer,
			utilmetric.MetricData{Value: float64(cpu.OcrReadDrams), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricIMCWriteContainer,
			utilmetric.MetricData{Value: float64(cpu.ImcWrites), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricStoreAllInsContainer,
			utilmetric.MetricData{Value: float64(cpu.StoreAllIns), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricStoreInsContainer,
			utilmetric.MetricData{Value: float64(cpu.StoreIns), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(cpu.UpdateTime), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUCyclesContainer,
			utilmetric.MetricData{Value: float64(cpu.Cycles), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUInstructionsContainer,
			utilmetric.MetricData{Value: float64(cpu.Instructions), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPULoadRunnableContainer,
			utilmetric.MetricData{Value: cpu.Load.RunnableOne, Time: &updateTime})
		// L3Misses is similar to OcrReadDrams
		if cpu.L3Misses > 0 {
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUL3CacheMissContainer,
				utilmetric.MetricData{Value: float64(cpu.L3Misses), Time: &updateTime})
		} else if cpu.OcrReadDrams > 0 {
			m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUL3CacheMissContainer,
				utilmetric.MetricData{Value: float64(cpu.OcrReadDrams), Time: &updateTime})
		}
		if cyclesOld.Value > 0 && instructionsOld.Value > 0 {
			instructionDiff := float64(cpu.Instructions) - instructionsOld.Value
			if instructionDiff > 0 {
				cpi := (float64(cpu.Cycles) - cyclesOld.Value) / instructionDiff
				// exponential weighted moving average
				lastData, err := m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricCPUCPIContainer)
				if err == nil && !lastData.Time.Equal(updateTime) {
					// newCPI = oldCPI * exp + CPI * (1 - exp)
					cpi = lastData.Value*Exp30s + cpi*(1-Exp30s)
				}

				m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricCPUCPIContainer,
					utilmetric.MetricData{Value: cpi, Time: &updateTime})
			}
		}

		if m.cpuToNumaMap == nil {
			return
		}
		numaCPUUsage := make(map[int]uint64)
		for cpuID, usage := range cpu.PercpuUsage {
			numaID := m.cpuToNumaMap[cpuID]
			numaCPUUsage[numaID] += usage
		}
		for numaID, usage := range numaCPUUsage {
			numaCPUUsageOld, err := m.metricStore.GetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageCountNUMAContainer)
			if err == nil && numaCPUUsageOld.Time.Before(updateTime) {
				rate := (float64(usage) - numaCPUUsageOld.Value) / updateTime.Sub(*numaCPUUsageOld.Time).Seconds() / 1000000000
				m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageNUMAContainer, utilmetric.MetricData{Value: rate, Time: &updateTime})
			}
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsCPUUsageCountNUMAContainer,
				utilmetric.MetricData{Value: float64(usage), Time: &updateTime})
		}
	}
}

func (m *MalachiteMetricsProvisioner) processContainerMemoryData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	lastUpdateTimeMetric, _ := m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricMemUpdateTimeContainer)

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Memory != nil {
		m.processContainerMemRelevantRate(podUID, containerName, cgStats, lastUpdateTimeMetric.Value)
		mem := cgStats.V1.Memory
		updateTime := time.Unix(cgStats.V1.Memory.UpdateTime, 0)

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemSwapContainer,
			utilmetric.MetricData{Value: float64(mem.TotalSwap), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemLimitContainer,
			utilmetric.MetricData{Value: float64(mem.MemoryLimitInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemTCPLimitContainer,
			utilmetric.MetricData{Value: float64(mem.KernMemoryTcpLimitInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUsageContainer,
			utilmetric.MetricData{Value: float64(mem.MemoryUsageInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUsageUserContainer,
			utilmetric.MetricData{Value: float64(mem.MemoryLimitInBytes - mem.KernMemoryUsageInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUsageKernContainer,
			utilmetric.MetricData{Value: float64(mem.KernMemoryUsageInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemRssContainer,
			utilmetric.MetricData{Value: float64(mem.TotalRss), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemCacheContainer,
			utilmetric.MetricData{Value: float64(mem.TotalCache), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemShmemContainer,
			utilmetric.MetricData{Value: float64(mem.TotalShmem), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemDirtyContainer,
			utilmetric.MetricData{Value: float64(mem.Dirty), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWritebackContainer,
			utilmetric.MetricData{Value: float64(mem.Writeback), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgfaultContainer,
			utilmetric.MetricData{Value: float64(mem.Pgfault), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgmajfaultContainer,
			utilmetric.MetricData{Value: float64(mem.Pgmajfault), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemAllocstallContainer,
			utilmetric.MetricData{Value: float64(mem.TotalAllocstall), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemKswapdstealContainer,
			utilmetric.MetricData{Value: float64(mem.KswapdSteal), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemOomContainer,
			utilmetric.MetricData{Value: float64(mem.BpfMemStat.OomCnt), Time: &updateTime})
		m.setContainerMbmTotalMetric(podUID, containerName, mem.Mb, &updateTime)
		// m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemScaleFactorContainer,
		//	utilmetric.MetricData{Value: general.UIntPointerToFloat64(mem.WatermarkScaleFactor), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(mem.UpdateTime), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemInactiveAnonContainer,
			utilmetric.MetricData{Value: float64(mem.TotalInactiveAnon), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemInactiveFileContainer,
			utilmetric.MetricData{Value: float64(mem.TotalInactiveFile), Time: &updateTime})
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Memory != nil {
		m.processContainerMemRelevantRate(podUID, containerName, cgStats, lastUpdateTimeMetric.Value)
		mem := cgStats.V2.Memory
		updateTime := time.Unix(cgStats.V2.Memory.UpdateTime, 0)

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemSwapLimitContainer,
			utilmetric.MetricData{Value: float64(mem.SwapMax), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemSwapContainer,
			utilmetric.MetricData{Value: float64(mem.SwapCurrent), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemKswapdstealContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.PgstealKswapd), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUsageContainer,
			utilmetric.MetricData{Value: float64(mem.MemoryUsageInBytes), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUsageKernContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Kernel), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemRssContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Anon), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemCacheContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.File), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemShmemContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Shmem), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgfaultContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Pgfault), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgmajfaultContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Pgmajfault), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemMappedCgroup,
			utilmetric.MetricData{Value: float64(mem.MemStats.FileDirty), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemDirtyContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.FileDirty), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemOomContainer,
			utilmetric.MetricData{Value: float64(mem.BpfMemStat.OomCnt), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWritebackContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.FileWriteback), Time: &updateTime})
		// m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemScaleFactorContainer,
		//	utilmetric.MetricData{Value: general.UInt64PointerToFloat64(mem.WatermarkScaleFactor), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemProactiveReclaimContainer,
			utilmetric.MetricData{Value: float64(mem.BpfMemStat.MemReclaimSettingSum), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(mem.UpdateTime), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgstealContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Pgsteal), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPgscanContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.Pgscan), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetRefaultContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetRefault), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetActivateContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetActivate), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemPsiAvg60Container,
			utilmetric.MetricData{Value: mem.MemPressure.Some.Avg60, Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemInactiveAnonContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.InactiveAnon), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemActiveAnonContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.ActiveAnon), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemActiveFileContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.ActiveFile), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemKswapdScanContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.PgscanKswapd), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemDirectStealContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.PgstealDirect), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemDirectScanContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.PgscanDirect), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetRefaultAnonContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetRefaultAnon), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemWorkingsetRefaultFileContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.WorkingsetRefaultFile), Time: &updateTime})

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemInactiveFileContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.InactiveFile), Time: &updateTime})
		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricMemMappedContainer,
			utilmetric.MetricData{Value: float64(mem.MemStats.FileMapped), Time: &updateTime})
		m.setContainerMbmTotalMetric(podUID, containerName, mem.Mb, &updateTime)
	}
}

func (m *MalachiteMetricsProvisioner) processContainerBlkIOData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	lastUpdateTime, _ := m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricBlkioUpdateTimeContainer)
	lastBpfFsData, _ := m.metricStore.GetContainerByStringIndex(podUID, containerName, consts.MetricBpfFsDataContainer).(malachitetypes.BpfFsData)

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Blkio != nil {
		io := cgStats.V1.Blkio
		updateTime := time.Unix(io.UpdateTime, 0)
		updateTimestampInSec := updateTime.Unix()

		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioReadIopsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsRead, io.BpfFsData.FsRead))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioWriteIopsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsWrite, io.BpfFsData.FsWrite))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioReadBpsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsReadBytes, io.BpfFsData.FsReadBytes))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioWriteBpsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsWriteBytes, io.BpfFsData.FsWriteBytes))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.metricStore.SetContainerByStringIndex(podUID, containerName, consts.MetricBpfFsDataContainer, io.BpfFsData)

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricBlkioUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(updateTimestampInSec), Time: &updateTime})
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Blkio != nil {
		io := cgStats.V2.Blkio
		updateTime := time.Unix(io.UpdateTime, 0)
		updateTimestampInSec := updateTime.Unix()

		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioReadIopsContainer,
			func() float64 { return float64(uint64CounterDelta(lastBpfFsData.FsRead, io.BpfFsData.FsRead)) },
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioWriteIopsContainer,
			func() float64 { return float64(uint64CounterDelta(lastBpfFsData.FsWrite, io.BpfFsData.FsWrite)) },
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioReadBpsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsReadBytes, io.BpfFsData.FsReadBytes))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.setContainerRateMetric(podUID, containerName, consts.MetricBlkioWriteBpsContainer,
			func() float64 {
				return float64(uint64CounterDelta(lastBpfFsData.FsWriteBytes, io.BpfFsData.FsWriteBytes))
			},
			int64(lastUpdateTime.Value), updateTimestampInSec)
		m.metricStore.SetContainerByStringIndex(podUID, containerName, consts.MetricBpfFsDataContainer, io.BpfFsData)

		m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricBlkioUpdateTimeContainer,
			utilmetric.MetricData{Value: float64(io.UpdateTime), Time: &updateTime})
	}
}

func (m *MalachiteMetricsProvisioner) processContainerNetData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}
	var net *malachitetypes.NetClsCgData
	if cgStats.CgroupType == "V1" && cgStats.V1 != nil {
		net = cgStats.V1.NetCls
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil {
		net = cgStats.V2.NetCls
	}
	if net == nil {
		return
	}
	updateTime := time.Unix(net.UpdateTime, 0)

	lastUpdateTimeMetric, _ := m.metricStore.GetContainerMetric(podUID, containerName, consts.MetricNetworkUpdateTimeContainer)
	m.processContainerNetRelevantRate(podUID, containerName, cgStats, lastUpdateTimeMetric.Value)

	m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricNetTcpRecvPacketsContainer, utilmetric.MetricData{
		Value: float64(net.BpfNetData.NetTCPRx),
		Time:  &updateTime,
	})
	m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricNetTcpSendPacketsContainer, utilmetric.MetricData{
		Value: float64(net.BpfNetData.NetTCPTx),
		Time:  &updateTime,
	})
	m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricNetTcpRecvBytesContainer, utilmetric.MetricData{
		Value: float64(net.BpfNetData.NetTCPRxBytes),
		Time:  &updateTime,
	})
	m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricNetTcpSendBytesContainer, utilmetric.MetricData{
		Value: float64(net.BpfNetData.NetTCPTxBytes),
		Time:  &updateTime,
	})

	m.metricStore.SetContainerMetric(podUID, containerName, consts.MetricNetworkUpdateTimeContainer, utilmetric.MetricData{
		Value: float64(updateTime.Unix()),
		Time:  &updateTime,
	})
}

// Currently, these valid perf event data are provided through types.MalachiteCgroupInfo.V1/V2.CPU by malachite.
// Keep an empty func here in case of that malachite provides more detailed perf event someday.
func (m *MalachiteMetricsProvisioner) processContainerPerfData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
}

func (m *MalachiteMetricsProvisioner) processContainerPerNumaMemoryData(podUID, containerName string, cgStats *malachitetypes.MalachiteCgroupInfo) {
	if cgStats == nil {
		return
	}

	if cgStats.CgroupType == "V1" && cgStats.V1 != nil && cgStats.V1.Memory != nil {
		numaStats := cgStats.V1.Memory.NumaStats
		updateTime := time.Unix(cgStats.V1.Memory.UpdateTime, 0)

		for _, data := range numaStats {
			numaName := strings.TrimPrefix(data.NumaName, "N")
			numaID, err := strconv.Atoi(numaName)
			if err != nil {
				klog.ErrorS(err, "failed to convert numaName %v", numaName)
				continue
			}
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemTotalPerNumaContainer,
				utilmetric.MetricData{Value: float64(data.Total << pageShift), Time: &updateTime})
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemFilePerNumaContainer,
				utilmetric.MetricData{Value: float64(data.File << pageShift), Time: &updateTime})
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemAnonPerNumaContainer,
				utilmetric.MetricData{Value: float64(data.Anon << pageShift), Time: &updateTime})
		}
	} else if cgStats.CgroupType == "V2" && cgStats.V2 != nil && cgStats.V2.Memory != nil {
		numaStats := cgStats.V2.Memory.MemNumaStats
		updateTime := time.Unix(cgStats.V2.Memory.UpdateTime, 0)

		for numa, data := range numaStats {
			numaName := strings.TrimPrefix(numa, "N")
			total := data.Anon + data.File + data.Unevictable
			numaID, err := strconv.Atoi(numaName)
			if err != nil {
				klog.ErrorS(err, "failed to convert numaName %v", numaName)
				continue
			}
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemTotalPerNumaContainer,
				utilmetric.MetricData{Value: float64(total), Time: &updateTime})
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemFilePerNumaContainer,
				utilmetric.MetricData{Value: float64(data.File), Time: &updateTime})
			m.metricStore.SetContainerNumaMetric(podUID, containerName, numaID, consts.MetricsMemAnonPerNumaContainer,
				utilmetric.MetricData{Value: float64(data.Anon), Time: &updateTime})
		}
	}
}
