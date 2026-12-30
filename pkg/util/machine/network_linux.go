//go:build linux
// +build linux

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

package machine

import (
	"errors"
	"fmt"
	"io/ioutil"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/moby/sys/mountinfo"
	"github.com/safchain/ethtool"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/global"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
	"github.com/kubewharf/katalyst-core/pkg/util/process"
	procm "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"
	sysm "github.com/kubewharf/katalyst-core/pkg/util/sysfs/manager"
)

const (
	nicPathNameDeviceFormatPCI = "devices/pci"
	nicPathNAMEBaseDir         = "class/net"
	pciPathNameBaseDir         = "bus/pci/devices"
	bondingMasterPath          = "bonding_masters"
)

const (
	netFileNameSpeed    = "speed"
	netFileNameNUMANode = "device/numa_node"
	netFileNameIBVerbs  = "device/infiniband_verbs"
	netFileNameIBCM     = "device/infiniband_cm"
	netFileNameIBMad    = "device/infiniband_mad"
	netDevPhysSwitchID  = "phys_switch_id"
	netDevPhysPortName  = "phys_port_name"
	netFileNamePhysfn   = "device/physfn"
	netFileNameNumVFS   = "device/sriov_numvfs"
	netFileNameEnable   = "device/enable"
	nicFileNameIfindex  = "ifindex"
	netOperstate        = "operstate"
	netUP               = "up"
	netEnable           = 1
)

const (
	DefaultNetNSDir    = "/var/run/netns"
	DefaultNetNSSysDir = "/sys"
	TmpNetNSSysDir     = "/qrm_tmp_sys/net_ns_sysfs"
	ClassNetBasePath   = "class/net"
	ClassNetFulPath    = "/sys/class/net"
	VirtioNetDriver    = "virtio_net"
	IrqRootPath        = "/proc/irq"
	InterruptsFile     = "/proc/interrupts"
	NetDevProcFile     = "/proc/net/dev"
	SoftnetStatFile    = "/proc/net/softnet_stat"
	SoftIrqsFile       = "/proc/softirqs"
)

var unsupportedQueue2IrqDrivers = []string{
	"mlx5_core.sf",
	"bytenic",
	"xsc",
}

var ignoredNicsDriver = sets.NewString(
	// Adalink NICs carry only low-bandwidth topology probes and heartbeats.
	// They do not need IRQ affinity tuning and do not support GetNicQueuesCount.
	"accel_asic",
)

const (
	gveNicQueueFilter    = "gve-ntfy-blk"
	gveNicQueueDelimeter = "@"
)

// nicQueueNameInfixes maps a sysfs driver name to the infix its queue irqs carry in /proc/interrupts,
// e.g. hisdk3 names queue irqs eth0_qp0, eth0_qp1. A new NIC with a proprietary queue
// naming only needs one entry here.
var nicQueueNameInfixes = map[string]string{
	NicDriverHISDK3: "_qp",
}

var ErrUnsupportedNicIrq2Queue = errors.New("unsupported nic irq to queue mapping")

var netnsMutex sync.Mutex

// GetExtraNetworkInfo collects network interface information from /sys/class/net and net.Interfaces.
// When multiple network namespaces are enabled, it executes in each namespace to gather NIC information.
// Returns ExtraNetworkInfo containing all discovered network interfaces and their attributes.
func GetExtraNetworkInfo(conf *global.MachineInfoConfiguration) (*ExtraNetworkInfo, error) {
	networkInfo := &ExtraNetworkInfo{}

	nsList := []string{DefaultNICNamespace}
	if conf.NetMultipleNS {
		if conf.NetNSDirAbsPath == "" {
			return nil, fmt.Errorf("GetNetworkInterfaces got nil netNSDirAbsPath")
		}

		if dirs, err := ioutil.ReadDir(conf.NetNSDirAbsPath); err != nil {
			return nil, err
		} else {
			for _, dir := range dirs {
				if !dir.IsDir() {
					nsList = append(nsList, dir.Name())
				}
			}
		}

		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	general.Infof("namespace list: %v", nsList)

	for _, ns := range nsList {
		nicsInNs, err := getNSNetworkHardwareTopology(ns, conf.NetNSDirAbsPath)
		if err != nil {
			// if multiple ns is disabled, we should block agent start
			// todo: to discuss if block agent start when any ns is parsed failed
			if !conf.NetMultipleNS {
				return nil, fmt.Errorf("failed to get network topology: %v", err)
			}

			general.Errorf("get network topology for ns %s failed: %v", ns, err)
			continue
		}

		networkInfo.Interface = append(networkInfo.Interface, nicsInNs...)
	}
	return networkInfo, nil
}

// DoNetNS executes a callback function within the specified network namespace.
// For the default namespace, runs callback in current namespace without modification.
// For other namespaces:
// 1. Locks OS thread to maintain namespace context
// 2. Creates temporary sysfs mount to isolate from host
// 3. Executes callback with isolated sysfs path
// 4. Cleans up mount and restores original namespace
func DoNetNS(nsName, netNSDirAbsPath string, cb func(sysFsDir string) error) error {
	netnsInfo := NetNSInfo{
		NSName:   nsName,
		NSAbsDir: netNSDirAbsPath,
	}

	nsc, err := netnsEnter(netnsInfo)
	if err != nil {
		return fmt.Errorf("failed to netnsEnter(%s), err %v", netnsInfo.NSName, err)
	}
	defer nsc.netnsExit()

	return cb(nsc.sysMountDir)
}

// getNSNetworkHardwareTopology discovers network interfaces and their hardware attributes
// within a specified network namespace. Handles both regular and bonded interfaces.
// Returns slice of InterfaceInfo containing NIC details like speed, NUMA node, etc.
func getNSNetworkHardwareTopology(nsName, netNSDirAbsPath string) ([]InterfaceInfo, error) {
	var nics []InterfaceInfo

	err := DoNetNS(nsName, netNSDirAbsPath, func(sysFsDir string) error {
		nicsBaseDirPath := path.Join(sysFsDir, nicPathNAMEBaseDir)
		nicDirs, err := os.ReadDir(nicsBaseDirPath)
		if err != nil {
			return err
		}

		bondingNICs := getBondingNetworkInterfaces(path.Join(nicsBaseDirPath, bondingMasterPath))

		nicsAddrMap, err := getInterfaceAddr()
		if err != nil {
			return err
		}

		for _, nicDir := range nicDirs {
			nicName := nicDir.Name()
			nicPath := path.Join(nicsBaseDirPath, nicName)

			devPath, err := filepath.EvalSymlinks(nicPath)
			if err != nil {
				general.Warningf("eval sym link: %s failed with error: %v", nicPath, err)
				continue
			}

			// only return PCI NIC
			if !strings.Contains(devPath, nicPathNameDeviceFormatPCI) && !bondingNICs.Has(nicName) {
				general.Warningf("skip nic: %s with devPath: %s which isn't pci device", nicName, devPath)
				continue
			}

			nic := InterfaceInfo{
				NetNSInfo: NetNSInfo{
					NSName:   nsName,
					NSAbsDir: netNSDirAbsPath,
				},
				Name: nicName,
			}
			if nicAddr, exist := nicsAddrMap[nicName]; exist {
				nic.Addr = nicAddr
			}

			getInterfaceIndex(nicsBaseDirPath, &nic)
			getInterfaceAttr(&nic, nicPath)

			general.Infof("discover nic: %#v", nic)
			nics = append(nics, nic)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return nics, nil
}

func getInterfaceIndex(nicsBaseDirPath string, info *InterfaceInfo) {
	if info == nil {
		return
	}

	nicName := info.Name
	iface, err := net.InterfaceByName(nicName)
	if err != nil {
		general.Warningf("failed to InterfaceByName(%s), err %v", nicName, err)
		ifIndex, err := getIfIndexFromSys(nicsBaseDirPath, nicName)
		if err != nil {
			general.Errorf("failed to get %s interface index from sys: %v", nicName, err)
			return
		}
		info.IfIndex = ifIndex
		return
	}
	info.IfIndex = iface.Index
}

// getInterfaceAttr parses key information from system files
func getInterfaceAttr(info *InterfaceInfo, nicPath string) {
	if nicNUMANode, err := general.ReadFileIntoInt(path.Join(nicPath, netFileNameNUMANode)); err != nil {
		general.Errorf("ns %v name %v, read NUMA node failed with error: %v. Suppose it's associated with NUMA node 0", info.NSName, info.Name, err)
		// some net device files are missed on VMs (e.g. "device/numanode")
		info.NumaNode = -1
	} else {
		info.NumaNode = nicNUMANode
		if info.NumaNode == -1 {
			// the "device/numanode" file is filled with -1 on some VMs (e.g. byte-vm), we should return 0 instead
			general.Errorf("Invalid NUMA node %v for interface %v. Suppose it's associated with NUMA node 0", info.NumaNode, info.Name)
		}
	}

	if general.IsPathExists(path.Join(nicPath, netFileNameEnable)) {
		if nicEnabledStatus, err := general.ReadFileIntoInt(path.Join(nicPath, netFileNameEnable)); err != nil {
			general.Errorf("ns %v name %v, read enable status failed with error: %v", info.NSName, info.Name, err)
			info.Enable = false
		} else {
			info.Enable = nicEnabledStatus == netEnable
		}
	} else {
		// some VMs do not have "device/enable" file under nicPath, we can read "operstate" for nic status instead
		if nicUPStatus, err := general.ReadFileIntoLines(path.Join(nicPath, netOperstate)); err != nil || len(nicUPStatus) == 0 {
			general.Errorf("ns %v name %v, read operstate failed with error: %v", info.NSName, info.Name, err)
			info.Enable = false
		} else {
			info.Enable = nicUPStatus[0] == netUP
		}
	}

	if nicSpeed, err := general.ReadFileIntoInt(path.Join(nicPath, netFileNameSpeed)); err != nil {
		general.Errorf("ns %v name %v, read speed failed with error: %v", info.NSName, info.Name, err)
		info.Speed = -1
	} else {
		info.Speed = nicSpeed
	}

	pciAddr, err := GetNicPCIAddr(nicPath)
	if err != nil {
		general.Errorf("failed to get pci addr from ns %v name %v, err: %v", info.NSName, info.Name, err)
	} else {
		info.PCIAddr = pciAddr
	}
}

func getIfIndexFromSys(nicsBaseDirPath, nicName string) (int, error) {
	ifIndexPath := path.Join(nicsBaseDirPath, nicName, nicFileNameIfindex)
	b, err := os.ReadFile(ifIndexPath)
	if err != nil {
		return 0, err
	}

	ifindex, err := strconv.Atoi(strings.TrimSpace(strings.TrimRight(string(b), "\n")))
	if err != nil {
		return 0, err
	}

	return ifindex, nil
}

// getInterfaceAddr get interface address which is map of interface name to
// its interface address which includes both ipv6 and ipv4 address.
func getInterfaceAddr() (map[string]*IfaceAddr, error) {
	var err error

	ias := make(map[string]*IfaceAddr)

	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	for _, i := range interfaces {
		addr, err := GetInterfaceAddr(i)
		if err != nil {
			general.Warningf("failed to get interface addr from %v, err %v", i, err)
			continue
		}

		if addr != nil {
			ias[i.Name] = addr
		}
	}

	return ias, nil
}

func getBondingNetworkInterfaces(bondingMasterPath string) sets.String {
	bondingNICs := sets.String{}
	lines, err := general.ReadFileIntoLines(bondingMasterPath)
	if err != nil {
		return bondingNICs
	}
	for _, line := range lines {
		nics := strings.Split(line, " ")
		for _, nic := range nics {
			bondingNICs.Insert(nic)
		}
	}
	return bondingNICs
}

func SetIrqAffinityCPUs(irq int, cpus []int64) error {
	if irq <= 0 {
		return fmt.Errorf("invalid irq: %d", irq)
	}
	if len(cpus) == 0 {
		return fmt.Errorf("empty cpus")
	}

	cpusets, err := NewCPUSetInt64(cpus...)
	if err != nil {
		return fmt.Errorf("failed to new cpu set int64(%v): %v", cpus, err)
	}

	if err = procm.ApplyProcInterrupts(irq, cpusets.String()); err != nil {
		return fmt.Errorf("failed to apply proc interrupts, err %v", err)
	}

	return nil
}

func SetIrqAffinity(irq int, cpu int64) error {
	if irq <= 0 {
		return fmt.Errorf("invalid irq: %d", irq)
	}

	if cpu < 0 {
		return fmt.Errorf("invalid cpu: %d", cpu)
	}

	cs := CPUSet{true, make(map[int]struct{})}
	err := cs.AddInt64(cpu)
	if err != nil {
		return fmt.Errorf("failed to add cpu: %d to cpuset, err %v", cpu, err)
	}

	if err = procm.ApplyProcInterrupts(irq, cs.String()); err != nil {
		return fmt.Errorf("failed to apply proc interrupts, err %v", err)
	}

	return nil
}

func GetIrqAffinityCPUs(irq int) ([]int64, error) {
	if irq <= 0 {
		return nil, fmt.Errorf("invalid irq: %d", irq)
	}

	irqProcDir := fmt.Sprintf("%s/%d", IrqRootPath, irq)
	if _, err := os.Stat(irqProcDir); err != nil && os.IsNotExist(err) {
		return nil, fmt.Errorf("%d is not exist", irq)
	}

	smpAffinityListPath := path.Join(irqProcDir, "smp_affinity_list")
	cpuList, err := general.ParseLinuxListFormatFromFile(smpAffinityListPath)
	if err != nil {
		return nil, fmt.Errorf("failed to ParseLinuxListFormatFromFile(%s), err %v", smpAffinityListPath, err)
	}
	return cpuList, nil
}

func setNicRxQueueRPS(nic *NicBasicInfo, queue int, rpsConf string) error {
	if queue < 0 || queue >= nic.QueueNum {
		return fmt.Errorf("invalid rx queue %d", queue)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	if err = sysm.SetNicRxQueueRPS(nsc.sysMountDir, nic.Name, queue, rpsConf); err != nil {
		return fmt.Errorf("failed to set nic %s rx queue %d rps to %v, sys mount dir: %v, err %v", nic.Name, queue, rpsConf, nsc.sysMountDir, err)
	}

	return nil
}

func SetNicRxQueueRPS(nic *NicBasicInfo, queue int, destCpus []int64) error {
	// calculate rps
	rpsConf, _ := general.ConvertIntSliceToBitmapString(destCpus)

	return setNicRxQueueRPS(nic, queue, rpsConf)
}

func ClearNicRxQueueRPS(nic *NicBasicInfo, queue int) error {
	return setNicRxQueueRPS(nic, queue, "0")
}

func IsZeroBitmap(bitmapStr string) bool {
	fields := strings.Split(bitmapStr, ",")
	for _, field := range fields {
		val, err := strconv.ParseInt(field, 16, 64)
		if err != nil {
			return false
		}
		if val != 0 {
			return false
		}
	}

	return true
}

func ComparesHexBitmapStrings(a string, b string) bool {
	a = strings.TrimSpace(a)
	a = strings.ReplaceAll(a, ",", "")
	a = strings.TrimLeft(a, "0")

	b = strings.TrimSpace(b)
	b = strings.ReplaceAll(b, ",", "")
	b = strings.TrimLeft(b, "0")

	return a == b
}

func GetNicRxQueueRpsConf(nic *NicBasicInfo, queue int) (string, error) {
	if queue < 0 || queue >= nic.QueueNum {
		return "", fmt.Errorf("invalid rx queue %d", queue)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return "", fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	return sysm.GetNicRxQueueRPS(nsc.sysMountDir, nic.Name, queue)
}

func GetNicRxQueuesRpsConf(nic *NicBasicInfo) (map[int]string, error) {
	if nic.QueueNum <= 0 {
		return nil, fmt.Errorf("invalid queue number %d", nic.QueueNum)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	rxQueuesRpsConf := make(map[int]string)
	for i := 0; i < nic.QueueNum; i++ {
		conf, err := sysm.GetNicRxQueueRPS(nsc.sysMountDir, nic.Name, i)
		if err != nil {
			return nil, err
		}
		rxQueuesRpsConf[i] = conf
	}

	return rxQueuesRpsConf, nil
}

func setNicTxQueueXPS(nic *NicBasicInfo, queue int, xpsConf string) error {
	if queue < 0 || queue >= nic.QueueNum {
		return fmt.Errorf("invalid tx queue %d", queue)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	if err = sysm.SetNicTxQueueXPS(nsc.sysMountDir, nic.Name, queue, xpsConf); err != nil {
		return fmt.Errorf("failed to set nic %s tx queue %d xps to %v, sys mount dir: %v, err %v", nic.Name, queue, xpsConf, nsc.sysMountDir, err)
	}

	return nil
}

func SetNicTxQueueXPS(nic *NicBasicInfo, queue int, destCpus []int64) error {
	// calculate xps
	xpsConf, _ := general.ConvertIntSliceToBitmapString(destCpus)

	return setNicTxQueueXPS(nic, queue, xpsConf)
}

func ClearNicTxQueueXPS(nic *NicBasicInfo, queue int) error {
	return setNicTxQueueXPS(nic, queue, "0")
}

func GetNicTxQueuesXpsConf(nic *NicBasicInfo) (map[int]string, error) {
	if nic.QueueNum <= 0 {
		return nil, fmt.Errorf("invalid queue number %d", nic.QueueNum)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	txQueuesXpsConf := make(map[int]string)
	for i := 0; i < nic.QueueNum; i++ {
		conf, err := sysm.GetNicTxQueueXPS(nsc.sysMountDir, nic.Name, i)
		if err != nil {
			return nil, err
		}
		txQueuesXpsConf[i] = conf
	}

	return txQueuesXpsConf, nil
}

// NicInterruptInfo contains the fields needed to match an interrupt to a NIC queue.
type NicInterruptInfo struct {
	Irq      int
	QueueStr string
}

// GetNicInterruptsInfo reads /proc/interrupts once and preserves interrupt order.
// CPU counters and non-numeric interrupt entries are not needed for queue matching.
func GetNicInterruptsInfo() ([]NicInterruptInfo, error) {
	b, err := os.ReadFile(InterruptsFile)
	if err != nil {
		return nil, fmt.Errorf("failed to ReadFile(%s), err %w", InterruptsFile, err)
	}

	var interruptsInfo []NicInterruptInfo
	for _, line := range strings.Split(string(b), "\n") {
		cols := strings.Fields(line)
		if len(cols) < 2 || !strings.HasSuffix(cols[0], ":") {
			continue
		}

		irq, err := strconv.Atoi(strings.TrimSuffix(cols[0], ":"))
		if err != nil || irq < 0 {
			continue
		}

		interruptsInfo = append(interruptsInfo, NicInterruptInfo{
			Irq: irq,
			// Avoid retaining the CPU counters through a substring of the file.
			QueueStr: strings.Clone(cols[len(cols)-1]),
		})
	}
	return interruptsInfo, nil
}

func getGVENicQueue2Irq(nicInfo *NicBasicInfo, interruptsInfo []NicInterruptInfo) (map[int]int, map[int]int, error) {
	if len(nicInfo.Irqs) < nicInfo.QueueNum*2 {
		return nil, nil, fmt.Errorf("%s total irqs count(%d) of all irqs %+v less than 2 * queueNum(%d)",
			nicInfo, len(nicInfo.Irqs), nicInfo.Irqs, nicInfo.QueueNum)
	}
	nicAllIrqs := sets.NewInt(nicInfo.Irqs...)
	queue2Irq := make(map[int]int)

	for _, info := range interruptsInfo {
		irq, queueStr := info.Irq, info.QueueStr
		if !nicAllIrqs.Has(irq) {
			continue
		}

		if !strings.Contains(queueStr, gveNicQueueFilter) {
			continue
		}

		queueCols := strings.Split(queueStr, gveNicQueueDelimeter)
		if len(queueCols) < 2 {
			continue
		}

		queue, err := strconv.Atoi(strings.TrimPrefix(queueCols[0], gveNicQueueFilter))
		if err != nil {
			continue
		}

		queue2Irq[queue] = irq
	}

	if len(queue2Irq) < nicInfo.QueueNum*2 {
		return nil, nil, fmt.Errorf("%s total count (%d) of tx/rx irqs %+v is not equal to 2 * queueNum(%d)",
			nicInfo, len(queue2Irq), queue2Irq, nicInfo.QueueNum)
	}

	txQueue2Irq := make(map[int]int)
	rxQueue2Irq := make(map[int]int)
	firstRxQueueIndex := len(queue2Irq) / 2

	for queue, irq := range queue2Irq {
		// low half are tx queues, high half are rx queues,
		// refer to gve_tx_idx_to_ntfy, gve_rx_idx_to_ntfy, gve_tx_add_to_block, gve_rx_add_to_block, gve_napi_poll functions
		// from https://code.byted.org/data-system-ste/compute-virtual-ethernet-linux/tree/master/usr/src/gve-1.4.9+byted1
		// and gve nic shrunk queues's irqs still exist in /proc/interrupts, e.g., when nic's queue number changed from 32 to 16,
		// nic's original 32 queues's irqs still exist in /proc/interrupts
		if queue < nicInfo.QueueNum {
			txQueue2Irq[queue] = irq
		} else if queue >= firstRxQueueIndex && queue < firstRxQueueIndex+nicInfo.QueueNum {
			rxQueue2Irq[queue-firstRxQueueIndex] = irq
		}
	}

	return rxQueue2Irq, txQueue2Irq, nil
}

func isUnsupportedNicQueue2Irq(nic *NicBasicInfo) bool {
	if nic == nil {
		return false
	}

	for _, drv := range unsupportedQueue2IrqDrivers {
		if strings.HasPrefix(nic.Driver, drv) {
			return true
		}
	}
	return false
}

// GetNicQueue2IrqWithQueueFilter get the queue to irq map with queue filter
// the "same" queue may match multiple irqs, e.g., nics with the same name from different netns and sriov vfs
// queueFilters can not be empty.
func GetNicQueue2IrqWithQueueFilter(nicInfo *NicBasicInfo, queueFilters []string, queueDelimeter string, interruptsInfo []NicInterruptInfo) (map[int]int, error) {
	nicAllIrqs := make(map[int]interface{})
	for _, irq := range nicInfo.Irqs {
		nicAllIrqs[irq] = nil
	}

	pciAddrIsFilter := false
	for _, filter := range queueFilters {
		if filter == nicInfo.PCIAddr {
			pciAddrIsFilter = true
			break
		}
	}

	queue2Irq := make(map[int]int)

	for _, info := range interruptsInfo {
		irq, queueStr := info.Irq, info.QueueStr

		containsAllFilters := true
		for _, filter := range queueFilters {
			if !strings.Contains(queueStr, filter) {
				containsAllFilters = false
				break
			}
		}
		if !containsAllFilters {
			continue
		}

		// some nics may not have /sys/class/net/<xxx>/device/msi_irqs, so its corresponding NicBasicInfo.Irqs is empty
		if len(nicAllIrqs) > 0 {
			if _, ok := nicAllIrqs[irq]; !ok {
				continue
			}
		}

		queueCols := strings.Split(queueStr, queueDelimeter)
		if len(queueCols) < 2 {
			continue
		}

		findQueue := -1
		for _, col := range queueCols {
			isFilter := false
			for _, filter := range queueFilters {
				if col == filter {
					isFilter = true
					break
				}
			}

			if isFilter {
				continue
			}

			queue, err := strconv.Atoi(col)
			if err == nil {
				findQueue = queue
				break
			}
		}
		if findQueue >= 0 {
			if findQueue >= nicInfo.QueueNum {
				klog.Errorf("%s: %d: %s queue %d greater than queue num %d", nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, findQueue, nicInfo.QueueNum)
				continue
			}

			if i, ok := queue2Irq[findQueue]; ok {
				klog.Errorf("%s: %d: %s queue %d has multiple irqs {%d, %d}", nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, findQueue, i, irq)
				continue
			}
			queue2Irq[findQueue] = irq
			continue
		}

		if pciAddrIsFilter {
			var numArray []byte
			byteArray := []byte(queueCols[0])

			for i := len(byteArray) - 1; i >= 0; i-- {
				b := byteArray[i]
				if b >= '0' && b <= '9' {
					numArray = append([]byte{b}, numArray...)
				} else {
					break
				}
			}

			if len(numArray) == 0 {
				continue
			}

			queue, err := strconv.Atoi(string(numArray))
			if err != nil {
				continue
			}

			if queue >= nicInfo.QueueNum {
				klog.Errorf("%s: %d: %s queue %d greater than queue num %d", nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, queue, nicInfo.QueueNum)
				continue
			}

			if i, ok := queue2Irq[queue]; ok {
				klog.Errorf("%s: %d: %s queue %d has multiple irqs {%d, %d}", nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, queue, i, irq)
				continue
			}
			queue2Irq[queue] = irq
		}
	}

	if len(queue2Irq) > 0 && len(queue2Irq) != nicInfo.QueueNum {
		return nil, fmt.Errorf("%s: %d: %s queue2Irq length %d is NOT equal to queue num %d", nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, len(queue2Irq), nicInfo.QueueNum)
	}

	return queue2Irq, nil
}

// getNicQueue2IrqByNameInfix matches queue irqs named <nicName><infix><queueNumber>, e.g. eth0_qp0.
// One irq serves both directions of such a queue, so only the rx side is returned.
func getNicQueue2IrqByNameInfix(nicInfo *NicBasicInfo, infix string, interruptsInfo []NicInterruptInfo) (map[int]int, error) {
	queuePrefix := nicInfo.Name + infix
	nicAllIrqs := sets.NewInt(nicInfo.Irqs...)

	queue2Irq := make(map[int]int)
	for _, info := range interruptsInfo {
		if !strings.HasPrefix(info.QueueStr, queuePrefix) {
			continue
		}

		// Verify IRQ ownership when the NIC's IRQ list is available from sysfs.
		// Otherwise, rely on the queue name to identify the NIC.
		if nicAllIrqs.Len() > 0 && !nicAllIrqs.Has(info.Irq) {
			continue
		}

		queue, err := strconv.Atoi(strings.TrimPrefix(info.QueueStr, queuePrefix))
		if err != nil || queue < 0 || queue >= nicInfo.QueueNum {
			continue
		}

		// Reject conflicting IRQs for one queue, regardless of ownership availability.
		if existingIRQ, ok := queue2Irq[queue]; ok {
			if existingIRQ != info.Irq {
				return nil, fmt.Errorf("%s: %d: %s queue %d matches conflicting IRQs %d and %d",
					nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, queue, existingIRQ, info.Irq)
			}
			continue
		}
		queue2Irq[queue] = info.Irq
	}

	if len(queue2Irq) != nicInfo.QueueNum {
		return nil, fmt.Errorf("%s: %d: %s matched %d of %d queues with prefix %s",
			nicInfo.NSName, nicInfo.IfIndex, nicInfo.Name, len(queue2Irq), nicInfo.QueueNum, queuePrefix)
	}

	return queue2Irq, nil
}

// GetNicQueue2Irq matches NIC queues against a snapshot from GetNicInterruptsInfo.
func GetNicQueue2Irq(nicInfo *NicBasicInfo, interruptsInfo []NicInterruptInfo) (map[int]int, map[int]int, error) {
	if strings.HasPrefix(nicInfo.Driver, NicDriverGVE) {
		return getGVENicQueue2Irq(nicInfo, interruptsInfo)
	}

	if nicInfo.IsVirtioNetDev {
		queueFilter := fmt.Sprintf("%s-input", nicInfo.VirtioNetName)
		queueDelimeter := "."

		queue2Irq, err := GetNicQueue2IrqWithQueueFilter(nicInfo, []string{queueFilter}, queueDelimeter, interruptsInfo)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to GetNicQueue2IrqWithQueueFilter(%s, %s), err %v", queueFilter, queueDelimeter, err)
		}

		if len(queue2Irq) != nicInfo.QueueNum {
			return nil, nil, fmt.Errorf("failed to find matched input queue in %s for virtio nic %d: %s, virtio name: %s", InterruptsFile, nicInfo.IfIndex, nicInfo.Name, nicInfo.VirtioNetName)
		}

		queueFilter = fmt.Sprintf("%s-output", nicInfo.VirtioNetName)
		txQueue2Irq, err := GetNicQueue2IrqWithQueueFilter(nicInfo, []string{queueFilter}, queueDelimeter, interruptsInfo)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to GetNicQueue2IrqWithQueueFilter(%s, %s), err %v", queueFilter, queueDelimeter, err)
		}

		if len(txQueue2Irq) != nicInfo.QueueNum {
			return nil, nil, fmt.Errorf("failed to find matched output queue in %s for virtio nic %d: %s, virtio name: %s", InterruptsFile, nicInfo.IfIndex, nicInfo.Name, nicInfo.VirtioNetName)
		}

		return queue2Irq, txQueue2Irq, nil
	}

	txQueue2Irq := make(map[int]int)
	queueFilter := nicInfo.Name
	queueDelimeter := "-"

	queue2Irq, err := GetNicQueue2IrqWithQueueFilter(nicInfo, []string{queueFilter}, queueDelimeter, interruptsInfo)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to GetNicQueue2IrqWithQueueFilter(%s, %s), err %v", queueFilter, queueDelimeter, err)
	}

	if len(queue2Irq) == nicInfo.QueueNum {
		return queue2Irq, txQueue2Irq, nil
	}

	// some mlx driver version naming queue in /proc/interrupts as format mlx5_comp<queue number>@pci:<pci addr>, like mlx5_comp52@pci:0000:5e:00.0
	// xsc nic naming queue in /proc/interrupts as format xsc_comp<queue number>@pci:<pci addr>, like xsc_comp52@pci:0000:41:00.0
	if nicInfo.PCIAddr != "" {
		queueFilters := []string{nicInfo.PCIAddr, "comp"}
		queueDelimeter = "@"

		queue2Irq, err := GetNicQueue2IrqWithQueueFilter(nicInfo, queueFilters, queueDelimeter, interruptsInfo)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to GetNicQueue2IrqWithQueueFilter(%s, %+v), err %v", queueFilters, queueDelimeter, err)
		}

		if len(queue2Irq) == nicInfo.QueueNum {
			return queue2Irq, txQueue2Irq, nil
		}
	}

	// mlx/bnx sriov naming vf name as ethx_y, like eth0_6, vf's queue name still use ethx, but the same PF's all VFs share the same queue name in /proc/interrupts
	cols := strings.Split(nicInfo.Name, "_")
	if len(cols) == 2 {
		queueFilter = cols[0]
		queueDelimeter = "-"

		queue2Irq, err := GetNicQueue2IrqWithQueueFilter(nicInfo, []string{queueFilter}, queueDelimeter, interruptsInfo)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to GetNicQueue2IrqWithQueueFilter(%s, %s), err %v", queueFilter, queueDelimeter, err)
		}

		if len(queue2Irq) == nicInfo.QueueNum {
			return queue2Irq, txQueue2Irq, nil
		}
	}

	if infix, ok := nicQueueNameInfixes[nicInfo.Driver]; ok {
		queue2Irq, err := getNicQueue2IrqByNameInfix(nicInfo, infix, interruptsInfo)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to getNicQueue2IrqByNameInfix(%s), err %v", infix, err)
		}
		return queue2Irq, txQueue2Irq, nil
	}

	if isUnsupportedNicQueue2Irq(nicInfo) {
		return nil, nil, ErrUnsupportedNicIrq2Queue
	}

	return nil, nil, fmt.Errorf("failed to find matched queue in %s for %d: %s", InterruptsFile, nicInfo.IfIndex, nicInfo.Name)
}

// GetIrqsAffinityCPUs before irq tuning initialization, one irq's smp_affinity_list may has multiple cpus
// after irq tuning initialization, one irq only affinity one cpu.
func GetIrqsAffinityCPUs(irqs []int) (map[int][]int64, error) {
	irq2CPUs := make(map[int][]int64)

	for _, irq := range irqs {
		cpus, err := GetIrqAffinityCPUs(irq)
		if err != nil {
			return nil, fmt.Errorf("failed to GetIrqAffinityCPUs(%d), err %v", irq, err)
		}
		irq2CPUs[irq] = cpus
	}
	return irq2CPUs, nil
}

// TidyUpNicIrqsAffinityCPUs re-configure irqs's affinity according to irq's cpu assignment(kernel apic_set_affinity -> irq_matrix_alloc ->  matrix_find_best_cpu)
// to make one irq affinity only one cpu.
// TidyUpNicIrqsAffinityCPUs may change irqs's actual affinitied cpu, because we do not know these cpus's affinitied irqs of other devices, include irqs of other nics,
// it's corner case that need to tidy up irqs affinity.
func TidyUpNicIrqsAffinityCPUs(irq2CPUs map[int][]int64) (map[int]int64, error) {
	var irqs []int
	for irq := range irq2CPUs {
		irqs = append(irqs, irq)
	}
	// irq-balance service configure irqs's affinity generally in irq's ascending order
	sort.Ints(irqs)

	cpuAffinitiedIrqsCount := make(map[int64]int)
	irq2CPU := make(map[int]int64)

	for _, irq := range irqs {
		affinityCPU := int64(-1)
		affinityCPUIrqsCount := -1
		cpus := irq2CPUs[irq]
		for _, cpu := range cpus {
			count, ok := cpuAffinitiedIrqsCount[cpu]
			if !ok {
				affinityCPU = cpu
				break
			}
			if affinityCPUIrqsCount == -1 || count < affinityCPUIrqsCount {
				affinityCPU = cpu
				affinityCPUIrqsCount = count
			}
		}

		err := SetIrqAffinity(irq, affinityCPU)
		if err != nil {
			return nil, fmt.Errorf("failed to SetIrqAffinity(%d, %d), err: %v", irq, affinityCPU, err)
		}

		if _, ok := cpuAffinitiedIrqsCount[affinityCPU]; ok {
			cpuAffinitiedIrqsCount[affinityCPU]++
		} else {
			cpuAffinitiedIrqsCount[affinityCPU] = 1
		}
		irq2CPU[irq] = affinityCPU
	}

	return irq2CPU, nil
}

func getNicDriver(nicSysPath string) (string, error) {
	linkPath := filepath.Join(nicSysPath, "device/driver")

	target, err := os.Readlink(linkPath)
	if err != nil {
		return "", fmt.Errorf("failed to read symlink for %s: err %v", linkPath, err)
	}

	return filepath.Base(target), nil
}

// GetNicIrqs get nic's all irqs, including rx-tx irqs, and some irqs used for control
func GetNicIrqs(nicSysPath string) ([]int, error) {
	msiIrqsDir := filepath.Join(nicSysPath, "device/msi_irqs")

	dirEnts, err := os.ReadDir(msiIrqsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to ReadDir(%s), err %v", msiIrqsDir, err)
	}

	var irqs []int
	for _, d := range dirEnts {
		irq, err := strconv.Atoi(d.Name())
		if err != nil {
			klog.Warningf("failed to Atoi(%s), err %v", d.Name(), err)
			continue
		}
		irqs = append(irqs, irq)
	}
	sort.Ints(irqs)
	return irqs, nil
}

func GetNicQueuesCount(nicName string) (int, error) {
	ec := &EthtoolChannels{
		Cmd: ETHTOOL_GCHANNELS,
	}

	var ifr Ifreq
	copy(ifr.Name[:], nicName)
	ifr.Data = uintptr(unsafe.Pointer(ec))

	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(fd)

	_, _, errno := unix.Syscall(
		unix.SYS_IOCTL,
		uintptr(fd),
		uintptr(SIOCETHTOOL),
		uintptr(unsafe.Pointer(&ifr)),
	)
	if errno != 0 {
		return -1, fmt.Errorf("ioctl SIOCETHTOOL failed: %v", errno)
	}

	if ec.CombinedCount == 0 {
		return int(ec.RxCount), nil
	}
	return int(ec.CombinedCount), nil
}

// nicSysPath like "/sys/class/net/eth0"
// N.B., bnx sriov vf dose not hava corresponding /sys/class/net/ethx_y/device file
func IsPCIDevice(nicSysPath string) bool {
	devRealPath, err := filepath.EvalSymlinks(nicSysPath)
	if err != nil {
		klog.Warningf("failed to EvalSymlinks(%s), err %v", nicSysPath, err)
		return false
	}

	if strings.Contains(devRealPath, "devices/pci") {
		return true
	}
	return false
}

func GetNicPCIAddr(nicSysPath string) (string, error) {
	nicDevSysPath := filepath.Join(nicSysPath, "device")
	devRealPath, err := filepath.EvalSymlinks(nicDevSysPath)
	if err != nil {
		return "", fmt.Errorf("failed to EvalSymlinks(%s), err %v", nicDevSysPath, err)
	}
	if IsVirtioNetDevice(nicSysPath) {
		return filepath.Base(filepath.Dir(devRealPath)), nil
	}
	return filepath.Base(devRealPath), nil
}

func IsVirtioNetDevice(nicSysPath string) bool {
	nicDrvSysPath := filepath.Join(nicSysPath, "device/driver")
	nicDrvSysPath, err := filepath.EvalSymlinks(nicDrvSysPath)
	if err != nil {
		klog.Warningf("failed to EvalSymlinks(%s), err %v", nicDrvSysPath, err)
		return false
	}
	if filepath.Base(nicDrvSysPath) == VirtioNetDriver {
		return true
	}

	return false
}

func GetNicVirtioName(nicSysPath string) (string, error) {
	nicDevSysPath := filepath.Join(nicSysPath, "device")
	devRealPath, err := filepath.EvalSymlinks(nicDevSysPath)
	if err != nil {
		return "", fmt.Errorf("failed to EvalSymlinks(%s), err %v", nicDevSysPath, err)
	}
	return filepath.Base(devRealPath), nil
}

// GetNicNumaNode get nic's numa node, /sys/class/net/ethX/device/numa_node not exist, or contains negative value, then return -1 as unknown socket bind
func GetNicNumaNode(nicSysPath string) (int, error) {
	nicBindNumaPath := filepath.Join(nicSysPath, "device/numa_node")
	if _, err := os.Stat(nicBindNumaPath); err != nil {
		// no /sys/class/net/ethX/device/numa_node file for virtio-net device, but numa_node can be acquired by general method
		// that read pci device's numa_node, like "/sys/devices/pci0000:16/0000:16:02.0/numa_node", which is available for all PCI devices.
		if os.IsNotExist(err) {
			nicDevPath := filepath.Join(nicSysPath, "device")
			devRealPath, err := filepath.EvalSymlinks(nicDevPath)
			if err != nil {
				return UnknownNumaNode, fmt.Errorf("failed to EvalSymlinks(%s), err %s", nicDevPath, err)
			}

			nicBindNumaPath = filepath.Join(filepath.Dir(devRealPath), "numa_node")
			if _, err := os.Stat(nicBindNumaPath); err != nil {
				return UnknownNumaNode, err
			}
		} else {
			return UnknownNumaNode, fmt.Errorf("failed to Stat(%s), err %v", nicBindNumaPath, err)
		}
	}

	b, err := os.ReadFile(nicBindNumaPath)
	if err != nil {
		return UnknownNumaNode, fmt.Errorf("failed to ReadFile(%s), err %v", nicBindNumaPath, err)
	}

	numaStr := strings.TrimSpace(strings.TrimRight(string(b), "\n"))
	numa, err := strconv.Atoi(numaStr)
	if err != nil {
		return UnknownNumaNode, fmt.Errorf("failed to Atoi(%s), err %v", numaStr, err)
	}

	// -1 storeed in /sys/class/net/device/numa_node for passthrough non-virtio device (e.g. mellanox SRIOV VF)
	if numa < 0 {
		return UnknownNumaNode, nil
	}

	return numa, nil
}

func GetIfIndex(nicName string, nicSysPath string) (int, error) {
	iface, err := net.InterfaceByName(nicName)
	if err != nil {
		klog.Warningf("failed to InterfaceByName(%s), err %v", nicName, err)
		ifIndex, err := GetIfIndexFromSys(nicSysPath)
		if err != nil {
			return -1, fmt.Errorf("failed to GetIfIndexFromSys(%s), err %v", nicSysPath, err)
		}
		return ifIndex, err
	}
	return iface.Index, nil
}

func GetIfIndexFromSys(nicSysPath string) (int, error) {
	ifIndexPath := filepath.Join(nicSysPath, "ifindex")
	b, err := os.ReadFile(ifIndexPath)
	if err != nil {
		return 0, err
	}

	ifindex, err := strconv.Atoi(strings.TrimSpace(strings.TrimRight(string(b), "\n")))
	if err != nil {
		return 0, err
	}

	return ifindex, nil
}

func IsBondingNetDevice(nicSysPath string) bool {
	if stat, err := os.Stat(filepath.Join(nicSysPath, "bonding")); err == nil && stat.IsDir() {
		return true
	}
	return false
}

func IsNetDevLinkUp(nicSysPath string) bool {
	nicLinkStatusFile := filepath.Join(nicSysPath, "operstate")
	b, err := os.ReadFile(nicLinkStatusFile)
	if err != nil {
		klog.Warningf("failed to ReadFile(%s), err %v", nicLinkStatusFile, err)
		return false
	}

	status := strings.TrimSpace(strings.TrimRight(string(b), "\n"))

	return status == "up"
}

func ListBondNetDevSlaves(nicSysPath string) ([]string, error) {
	if !IsBondingNetDevice(nicSysPath) {
		return nil, fmt.Errorf("%s is not bonding netdev", nicSysPath)
	}

	bondSlavesPath := filepath.Join(nicSysPath, "bonding/slaves")
	b, err := os.ReadFile(bondSlavesPath)
	if err != nil {
		return nil, fmt.Errorf("failed to ReadFile(%s), err %v", bondSlavesPath, err)
	}

	slaves := strings.Fields(strings.TrimRight(string(b), "\n"))

	return slaves, nil
}

func ListNetNS(netNSDir string) ([]NetNSInfo, error) {
	hostNetNSInode, err := process.GetProcessNameSpaceInode(1, process.NetNS)
	if err != nil {
		return nil, fmt.Errorf("failed to GetProcessNameSpaceInode(1, %s), err %v", process.NetNS, err)
	}

	if netNSDir == "" {
		netNSDir = DefaultNetNSDir
	}

	nsList := []NetNSInfo{
		{
			NSName:   DefaultNICNamespace,
			NSInode:  hostNetNSInode,
			NSAbsDir: netNSDir,
		},
	}

	dirEnts, err := os.ReadDir(netNSDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nsList, nil
		}
		return nil, err
	}

	for _, d := range dirEnts {
		if !d.IsDir() {
			netnsPath := filepath.Join(netNSDir, d.Name())
			inode, err := general.GetFileInode(netnsPath)
			if err != nil {
				if _, e := os.Stat(netnsPath); e != nil && os.IsNotExist(e) {
					continue
				}
				return nil, fmt.Errorf("failed to GetFileInode(%s), err %v", netnsPath, err)
			}

			nsList = append(nsList, NetNSInfo{
				NSName:   d.Name(),
				NSInode:  inode,
				NSAbsDir: netNSDir,
			})
		}
	}

	return nsList, nil
}

func NetNSExist(ns NetNSInfo) bool {
	if ns.NSName == DefaultNICNamespace {
		return true
	}

	netnsPath := filepath.Join(ns.NSAbsDir, ns.NSName)
	if _, err := os.Stat(netnsPath); err != nil && os.IsNotExist(err) {
		return false
	}

	return true
}

func netnsEnter(netnsInfo NetNSInfo) (*netnsSwitchContext, error) {
	var (
		originalNetNSHdl netns.NsHandle
		newNetNSHdl      netns.NsHandle
		err              error
	)

	// Must lock the OS thread when switching netns
	runtime.LockOSThread()

	defer func() {
		if err != nil {
			runtime.UnlockOSThread()
		}
	}()

	if netnsInfo.NSName == DefaultNICNamespace {
		return &netnsSwitchContext{
			newNetNSName: netnsInfo.NSName,
			sysMountDir:  DefaultNetNSSysDir,
		}, nil
	}

	netnsMutex.Lock()
	defer func() {
		if err != nil {
			netnsMutex.Unlock()
		}
	}()

	originalNetNSHdl, err = netns.Get()
	if err != nil {
		return nil, fmt.Errorf("failed to netns.Get, err %v", err)
	}

	defer func() {
		if err != nil {
			originalNetNSHdl.Close()
		}
	}()

	newNetNSPath := netnsInfo.GetNetNSAbsPath()
	newNetNSHdl, err = netns.GetFromPath(newNetNSPath)
	if err != nil {
		return nil, fmt.Errorf("failed to GetFromPath(%s), err %v", newNetNSPath, err)
	}

	defer func() {
		if err != nil {
			newNetNSHdl.Close()
		}
	}()

	if err = netns.Set(newNetNSHdl); err != nil {
		return nil, fmt.Errorf("failed to setns to %s, err %v", netnsInfo.NSName, err)
	}

	// Ensure we switch back to original netns on failure
	defer func() {
		if err != nil {
			if restoreErr := netns.Set(originalNetNSHdl); restoreErr != nil {
				klog.Fatalf("failed to restore original netns: %v", restoreErr)
			}
		}
	}()

	// Ensure /tmp/netns_sys exists
	if _, err = os.Stat(TmpNetNSSysDir); err != nil {
		if os.IsNotExist(err) {
			if err = os.MkdirAll(TmpNetNSSysDir, os.FileMode(0o755)); err != nil {
				return nil, fmt.Errorf("failed to create %s, err %v", TmpNetNSSysDir, err)
			}
		} else {
			return nil, fmt.Errorf("failed to stat %s, err %v", TmpNetNSSysDir, err)
		}
	}

	// Mount sysfs into the new netns
	var mounted bool
	mounted, err = mountinfo.Mounted(TmpNetNSSysDir)
	if err != nil {
		return nil, fmt.Errorf("check mounted dir: %s failed with error: %v", TmpNetNSSysDir, err)
	}
	if mounted {
		netSysDir := filepath.Join(TmpNetNSSysDir, ClassNetBasePath)
		if _, statErr := os.Stat(netSysDir); statErr == nil {
			klog.Warningf("sysfs already mounted at %s, maybe leaked", TmpNetNSSysDir)
		} else {
			klog.Warningf("failed to stat %s, err %v", netSysDir, statErr)
			err = fmt.Errorf("other fs has mounted at %s", TmpNetNSSysDir)
			return nil, err
		}
	} else {
		if err = syscall.Mount("sysfs", TmpNetNSSysDir, "sysfs", 0, ""); err != nil {
			return nil, fmt.Errorf("failed to mount sysfs at %s, err %v", TmpNetNSSysDir, err)
		}
	}

	return &netnsSwitchContext{
		originalNetNSHdl: originalNetNSHdl,
		newNetNSName:     netnsInfo.NSName,
		newNetNSHdl:      newNetNSHdl,
		sysMountDir:      TmpNetNSSysDir,
		sysDirRemounted:  true,
		locked:           true,
	}, nil
}

// netnsExit MUST be called after netnsEnter susccessfully
func (nsc *netnsSwitchContext) netnsExit() {
	defer runtime.UnlockOSThread()

	defer func() {
		if nsc.locked {
			netnsMutex.Unlock()
			nsc.locked = false
		}
	}()

	if nsc.newNetNSName == DefaultNICNamespace {
		return
	}

	// umount tmp sysfs in the new netns
	if nsc.sysDirRemounted && nsc.sysMountDir != "" {
		unmountTried := 0
	retry:
		if err := syscall.Unmount(nsc.sysMountDir, 0); err != nil {
			mounted, e := mountinfo.Mounted(nsc.sysMountDir)
			if e == nil && !mounted {
				klog.Warningf("%s has been unmountd, maybe unexpected unmount happened", nsc.sysMountDir)
			} else {
				if e != nil {
					klog.Errorf("check mounted dir: %s failed with error: %v", nsc.sysMountDir, e)
				}

				if unmountTried < 3 {
					unmountTried++
					// generally, the reason of unmount failure is that some files in the mountpoint are
					// being accessed by other processes.
					// Wait a while for other processes to finish accessing the files in the mountpoint (nsc.sysMountDir).
					time.Sleep(10 * time.Second)
					goto retry
				}

				klog.Errorf("failed to Unmount(%s), err %v", nsc.sysMountDir, err)
			}
		}
	}

	nsc.newNetNSHdl.Close()

	if err := netns.Set(nsc.originalNetNSHdl); err != nil {
		klog.Fatalf("failed to set netns to host netns, err %v", err)
	}
	nsc.originalNetNSHdl.Close()
}

func ListActiveUplinkNicsFromNetNS(netnsInfo NetNSInfo) ([]*NicBasicInfo, error) {
	nsc, err := netnsEnter(netnsInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to netnsEnter(%s), err %v", netnsInfo.NSName, err)
	}
	defer nsc.netnsExit()

	interfacesWithIPAddr, err := ListInterfacesWithIPAddr()
	interfacesWithIPAddrMap := make(map[string]interface{})
	for _, i := range interfacesWithIPAddr {
		interfacesWithIPAddrMap[i] = nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed ListInterfacesWithIPAddr, err %v", err)
	}

	netSysDir := filepath.Join(nsc.sysMountDir, ClassNetBasePath)
	dirEnts, err := os.ReadDir(netSysDir)
	if err != nil {
		return nil, fmt.Errorf("failed to ReadDir(%s), err %v", netSysDir, err)
	}

	var activeUplinkNics []string
	for _, d := range dirEnts {
		nicName := d.Name()
		nicSysPath := filepath.Join(netSysDir, nicName)

		if _, ok := interfacesWithIPAddrMap[nicName]; !ok {
			continue
		}

		if IsPCIDevice(nicSysPath) && IsNetDevLinkUp(nicSysPath) {
			activeUplinkNics = append(activeUplinkNics, nicName)
			continue
		}

		if IsBondingNetDevice(nicSysPath) {
			slaves, err := ListBondNetDevSlaves(nicSysPath)
			if err != nil {
				klog.Warningf("failed to ListBondNetDevSlaves(%s), err %v", nicSysPath, err)
				continue
			}

			// bonding's all link-up slaves are considered as avtive uplink nics regardless of bonding's mode
			for _, slave := range slaves {
				slaveSysPath := filepath.Join(netSysDir, slave)
				if IsPCIDevice(slaveSysPath) && IsNetDevLinkUp(slaveSysPath) {
					activeUplinkNics = append(activeUplinkNics, slave)
				}
			}
			continue
		}
	}

	var nics []*NicBasicInfo
	for _, n := range activeUplinkNics {
		nicSysPath := filepath.Join(netSysDir, n)

		driver, err := getNicDriver(nicSysPath)
		if err != nil {
			return nil, fmt.Errorf("failed to getNicDriver(%s), err %v", nicSysPath, err)
		}
		if ignoredNicsDriver.Has(driver) {
			continue
		}

		ifIndex, err := GetIfIndex(n, nicSysPath)
		if err != nil {
			return nil, fmt.Errorf("failed to GetIfIndex(%s), err %v", n, err)
		}

		pciAddr, err := GetNicPCIAddr(nicSysPath)
		if err != nil {
			return nil, fmt.Errorf("failed to GetNicPCIAddr(%s), err %v", nicSysPath, err)
		}

		numaNode, err := GetNicNumaNode(nicSysPath)
		if err != nil {
			return nil, fmt.Errorf("failed to GetNicNumaNode(%s), err %v", nicSysPath, err)
		}

		isVirtioNetDev := IsVirtioNetDevice(nicSysPath)
		virtioNetDevName := ""
		if isVirtioNetDev {
			virtioNetDevName, err = GetNicVirtioName(nicSysPath)
			if err != nil {
				return nil, fmt.Errorf("failed to GetNicVirtioName(%s), err %v", nicSysPath, err)
			}
		}

		irqs, err := GetNicIrqs(nicSysPath)
		if err != nil {
			// if there are two active uplink nics from different netns with the same nic name,
			// then we cannot tell apart two nic's irqs in /proc/interrupts,
			// we can use irqs from /sys/class/net/ethX/device/msi_irqs to resolve above confilicts in /proc/interrupts,
			// e.g., two nics with the same name "eth0", we can filter all eth0 irqs in /proc/interrupts, then further filter irq based on nic's msi irqs.
			// so even though get nic's msi irqs failed, needless to exit, print warning log is enough
			if !isVirtioNetDev {
				klog.Warningf("failed to GetNicIrqs(%s), err %v", nicSysPath, err)
			}
		}

		queueNum, err := GetNicQueuesCount(n)
		if err != nil {
			return nil, fmt.Errorf("failed to GetNicQueuesCount(%s), err %v", n, err)
		}

		nicInfo := &NicBasicInfo{
			InterfaceInfo: InterfaceInfo{
				NetNSInfo: netnsInfo,
				Name:      n,
				IfIndex:   ifIndex,
				PCIAddr:   pciAddr,
				NumaNode:  numaNode,
			},
			Driver:         driver,
			IsVirtioNetDev: isVirtioNetDev,
			VirtioNetName:  virtioNetDevName,
			Irqs:           irqs,
			QueueNum:       queueNum,
		}
		nics = append(nics, nicInfo)
	}

	return nics, nil
}

// ListInterfacesWithIPAddr list interfaces with ip address
func ListInterfacesWithIPAddr() ([]string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	var intfs []string

	for _, i := range interfaces {
		// if the interface is down or a loopback interface, we just skip it
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback > 0 {
			continue
		}

		addrs, err := i.Addrs()
		if err != nil {
			continue
		}

		if len(addrs) == 0 {
			continue
		}

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}

			// filter out ips that are not global uni-cast
			if !ip.IsGlobalUnicast() {
				continue
			}

			intfs = append(intfs, i.Name)
			break
		}
	}

	return intfs, nil
}

func ListActiveUplinkNics(netNSDir string, ignoredNetNSNamePrefixes []string) ([]*NicBasicInfo, error) {
	netnsList, err := ListNetNS(netNSDir)
	if err != nil {
		return nil, fmt.Errorf("failed to ListNetNS, err %v", err)
	}

	interruptsInfo, err := GetNicInterruptsInfo()
	if err != nil {
		return nil, fmt.Errorf("failed to GetNicInterruptsInfo, err %w", err)
	}

	var nics []*NicBasicInfo
	for _, ns := range netnsList {
		isIgnoredNetNS := false
		for _, prefix := range ignoredNetNSNamePrefixes {
			if strings.HasPrefix(ns.NSName, prefix) {
				isIgnoredNetNS = true
				break
			}
		}
		if isIgnoredNetNS {
			continue
		}

		netnsNics, err := ListActiveUplinkNicsFromNetNS(ns)
		if err != nil {
			if !NetNSExist(ns) {
				continue
			}
			return nil, fmt.Errorf("failed to ListActiveUplinkNicsFromNetNS(%s), err %v", ns.NSName, err)
		}

		for _, n := range netnsNics {
			queue2Irq, txQueue2Irq, err := GetNicQueue2Irq(n, interruptsInfo)
			if err != nil {
				if err == ErrUnsupportedNicIrq2Queue {
					continue
				}
				return nil, fmt.Errorf("failed to GetNicQueue2Irq for %d: %s, err %v", n.IfIndex, n.Name, err)
			}

			irq2Queue := make(map[int]int)
			for queue, irq := range queue2Irq {
				irq2Queue[irq] = queue
			}

			txIrq2Queue := make(map[int]int)
			for queue, irq := range txQueue2Irq {
				txIrq2Queue[irq] = queue
			}

			n.Queue2Irq = queue2Irq
			n.Irq2Queue = irq2Queue
			n.TxQueue2Irq = txQueue2Irq
			n.TxIrq2Queue = txIrq2Queue
			nics = append(nics, n)
		}
	}

	return nics, nil
}

func GetNetDevRxPackets(nic *NicBasicInfo) (uint64, error) {
	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return 0, fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	sysRxPacketsFile := filepath.Join(nsc.sysMountDir, ClassNetBasePath, nic.Name, "statistics/rx_packets")
	if _, err := os.Stat(sysRxPacketsFile); err == nil {
		rxPacket, err := general.ReadUint64FromFile(sysRxPacketsFile)
		if err == nil {
			return rxPacket, nil
		}
		klog.Errorf("failed to ReadUint64FromFile(%s), err %v", sysRxPacketsFile, err)
	} else {
		klog.Warningf("failed to stat(%s), err %v", sysRxPacketsFile, err)
	}

	// read rx packets from /proc/net/dev
	netDevs, err := procm.GetNetDev()
	if err != nil {
		return 0, fmt.Errorf("failed to GetNetDev(%s), err %v", nic.NSName, err)
	}
	rxPacket, ok := netDevs[nic.Name]
	if !ok {
		return 0, fmt.Errorf("failed to find %s in %s", nic.Name, NetDevProcFile)
	}

	return rxPacket.RxPackets, nil
}

func GetNicRxQueuePackets(nic *NicBasicInfo) (map[int]uint64, error) {
	driver := nic.Driver

	if !strings.HasPrefix(driver, NicDriverMLX) &&
		!strings.HasPrefix(driver, NicDriverBNX) &&
		!strings.HasPrefix(driver, NicDriverVirtioNet) &&
		!strings.HasPrefix(driver, NicDriverI40E) &&
		!strings.HasPrefix(driver, NicDriverIXGBE) {
		return nil, fmt.Errorf("unsupported driver: %s", driver)
	}

	nsc, err := netnsEnter(nic.NetNSInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to netnsEnter(%s), err %v", nic.NSName, err)
	}
	defer nsc.netnsExit()

	// Create a new Ethtool instance
	ethHandler, err := ethtool.NewEthtool()
	if err != nil {
		return nil, err
	}
	defer ethHandler.Close()

	// Get statistics for the interface
	stats, err := ethHandler.Stats(nic.Name)
	if err != nil {
		return nil, err
	}

	rxQueuePackets := make(map[int]uint64)

	for key, val := range stats {
		var queueStr string
		key = strings.TrimSpace(key)

		if strings.HasPrefix(driver, NicDriverMLX) {
			// mlx nic rx queue packets key:val format
			// key: rx60_packets
			// val: 89462756888
			if !strings.HasPrefix(key, "rx") {
				continue
			}

			if !strings.HasSuffix(key, "_packets") {
				continue
			}

			queueStr = strings.TrimSuffix(strings.TrimPrefix(key, "rx"), "_packets")
		} else if strings.HasPrefix(driver, NicDriverBNX) {
			// bnxt nic rx queue packets key:val format
			// key: [6]: rx_ucast_packets
			// val: 8304
			cols := strings.Fields(key)
			if len(cols) != 2 {
				continue
			}

			if cols[1] != "rx_ucast_packets" {
				continue
			}

			queueStr = strings.TrimSuffix(strings.TrimPrefix(cols[0], "["), "]:")
		} else if strings.HasPrefix(driver, NicDriverVirtioNet) {
			// virtio_net nic rx queue packets key:val format
			// key: rx_queue_6_packets
			// val: 51991567584
			if !strings.HasPrefix(key, "rx_queue_") {
				continue
			}

			if !strings.HasSuffix(key, "_packets") {
				continue
			}

			queueStr = strings.TrimSuffix(strings.TrimPrefix(key, "rx_queue_"), "_packets")
		} else if strings.HasPrefix(driver, NicDriverI40E) {
			// i40e nic rx queue packets key:val format
			// key: rx-39.packets
			// val: 2769830722
			if !strings.HasPrefix(key, "rx-") {
				continue
			}

			if !strings.HasSuffix(key, ".packets") {
				continue
			}

			queueStr = strings.TrimSuffix(strings.TrimPrefix(key, "rx-"), ".packets")
		} else if strings.HasPrefix(driver, NicDriverIXGBE) {
			// ixgbe nic rx queue packets key:val format
			// key: rx_queue_19_packets
			// val: 3994706599
			if !strings.HasPrefix(key, "rx_queue_") {
				continue
			}

			if !strings.HasSuffix(key, "_packets") {
				continue
			}

			queueStr = strings.TrimSuffix(strings.TrimPrefix(key, "rx_queue_"), "_packets")
		}

		queue, err := strconv.Atoi(queueStr)
		if err != nil {
			continue
		}

		if queue < 0 || queue >= nic.QueueNum {
			continue
		}
		rxQueuePackets[queue] = val
	}

	return rxQueuePackets, nil
}

func (n *NicBasicInfo) String() string {
	if n.NSName == "" {
		return fmt.Sprintf("%s(%d)", n.Name, n.IfIndex)
	} else {
		return fmt.Sprintf("%s:%s(%d)", n.NSName, n.Name, n.IfIndex)
	}
}

func (n *NicBasicInfo) UniqName() string {
	if n.NSName == "" {
		return fmt.Sprintf("%s", n.Name)
	} else {
		return fmt.Sprintf("%s/%s", n.NSName, n.Name)
	}
}

func (n *NicBasicInfo) Equal(other *NicBasicInfo) bool {
	if other == nil {
		return false
	}

	if n.NSName != other.NSName || n.NSInode != other.NSInode || n.Name != other.Name ||
		n.IfIndex != other.IfIndex || n.PCIAddr != other.PCIAddr || n.NumaNode != other.NumaNode ||
		n.IsVirtioNetDev != other.IsVirtioNetDev || n.VirtioNetName != other.VirtioNetName || n.QueueNum != other.QueueNum {
		return false
	}

	if len(n.Irqs) != len(other.Irqs) {
		return false
	}

	sort.Ints(n.Irqs)
	sort.Ints(other.Irqs)
	for i := range n.Irqs {
		if n.Irqs[i] != other.Irqs[i] {
			return false
		}
	}

	if len(n.Queue2Irq) != len(other.Queue2Irq) {
		return false
	}

	for queue, irq := range other.Queue2Irq {
		if i, ok := n.Queue2Irq[queue]; !ok || i != irq {
			return false
		}
	}

	if len(n.Irq2Queue) != len(other.Irq2Queue) {
		return false
	}

	for irq, queue := range other.Irq2Queue {
		if q, ok := n.Irq2Queue[irq]; !ok || q != queue {
			return false
		}
	}

	return true
}

func CompareNics(a, b []*NicBasicInfo) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

func CollectSoftNetStats(onlineCpus map[int64]bool) (map[int64]*SoftNetStat, error) {
	softnetStats := make(map[int64]*SoftNetStat)

	stats, err := procm.GetNetSoftnetStat()
	if err != nil {
		return nil, err
	}

	onlineCpuIDMax := int64(-1)
	for cpu := range onlineCpus {
		if onlineCpuIDMax == -1 || cpu > onlineCpuIDMax {
			onlineCpuIDMax = cpu
		}
	}

	cpu := int64(0)
	for _, stat := range stats {
		processed := stat.Processed
		timeSqueeze := stat.TimeSqueezed

		matchedCpu := int64(-1)
		for ; cpu <= onlineCpuIDMax; cpu++ {
			if _, ok := onlineCpus[cpu]; ok {
				matchedCpu = cpu
				cpu++
				break
			}
		}

		if matchedCpu == -1 {
			klog.Warningf("failed to find matched cpu")
			continue
		}

		softnetStats[matchedCpu] = &SoftNetStat{
			ProcessedPackets:   uint64(processed),
			TimeSqueezePackets: uint64(timeSqueeze),
		}
	}

	return softnetStats, nil
}

func CollectNetRxSoftirqStats() (map[int64]uint64, error) {
	cpuSoftirqCount := make(map[int64]uint64)

	softirqs, err := procm.GetSoftirqs()
	if err != nil {
		return nil, err
	}

	if len(softirqs.NetRx) == 0 {
		return nil, fmt.Errorf("failed to find NET_RX softirq stats in %s", SoftIrqsFile)
	}

	for cpu, softirq := range softirqs.NetRx {
		cpuSoftirqCount[int64(cpu)] = softirq
	}

	return cpuSoftirqCount, nil
}

func IsHostNetworkBonding() (bool, error) {
	netSysDir := filepath.Join(DefaultNetNSSysDir, ClassNetBasePath)
	dirEnts, err := os.ReadDir(netSysDir)
	if err != nil {
		return false, fmt.Errorf("failed to ReadDir(%s), err %v", netSysDir, err)
	}

	for _, d := range dirEnts {
		nicName := d.Name()
		nicSysPath := filepath.Join(netSysDir, nicName)

		if IsBondingNetDevice(nicSysPath) {
			return true, nil
		}
	}

	return false, nil
}

func GetInterfaceChannelsCombinedCount(name string) (int, error) {
	ethHandle, err := ethtool.NewEthtool()
	if err != nil {
		return -1, fmt.Errorf("failed to init ethtool: %v", err)
	}
	defer ethHandle.Close()

	channels, err := ethHandle.GetChannels(name)
	if err != nil {
		return -1, err
	}

	return int(channels.CombinedCount), nil
}
