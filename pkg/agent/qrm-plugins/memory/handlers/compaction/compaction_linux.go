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

// Package compaction holds the node-level memory-compaction primitives shared by the memory
// handlers (numacompact and fragmem): reading per-NUMA fragmentation state, triggering compaction
// via sysfs, discovering the per-NUMA kcompactd kernel threads, and skipping a node whose kcompactd
// is currently busy.
package compaction

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

const (
	// GlobalNUMAID selects whole-node compaction through procfs, not a NUMA node.
	GlobalNUMAID = -1

	// commandKcompactd is the comm prefix of the per-NUMA kcompactd kernel threads
	// ("kcompactd<numaID>", e.g. kcompactd0).
	commandKcompactd = "kcompactd"

	// buddyInfoFileName is the relative path under ProcFSRoot exposing per-NUMA buddy order counts.
	buddyInfoFileName = "buddyinfo"
)

var (
	// hostMemNodePath is the sysfs prefix for per-NUMA node knobs; "<node>/compact" triggers
	// node-level memory compaction. It is a variable so tests can use a fake sysfs tree.
	hostMemNodePath = "/sys/devices/system/node/node"

	// ProcFSRoot is the procfs mount point. It is a variable so tests can point it at a fake tree.
	ProcFSRoot = "/proc"

	// UnusableIndexFilePath exposes the kernel's per-NUMA, per-zone external fragmentation data.
	// It is a variable so tests can point it at a fake file.
	UnusableIndexFilePath = "/sys/kernel/debug/extfrag/unusable_index"

	// THPSizeFilePath exposes the transparent hugepage size in bytes. It is a variable so tests can
	// point it at a fake file.
	THPSizeFilePath = "/sys/kernel/mm/transparent_hugepage/hpage_pmd_size"

	// cachedTHPOrder is populated after the first successful THP-order calculation. Base page size
	// and THP page size are immutable for the lifetime of a running kernel.
	cachedTHPOrder   *int
	cachedTHPOrderMu sync.Mutex

	// numaKcompactdPid maps a NUMA node id to the pid of its kcompactd kernel thread, whose comm is
	// "kcompactd<numaID>". It is discovered once (see ensureNumaKcompactdPids) so that the per-cycle
	// state check does not have to walk /proc every time.
	numaKcompactdPid   = make(map[int]int)
	numaKcompactdPidMu sync.RWMutex

	// CompactMemoryNodeFn triggers per-NUMA sysfs or global procfs compaction and returns the write error.
	// It is a variable so that tests can observe compaction attempts without touching sysfs.
	CompactMemoryNodeFn = setHostMemCompact

	// numaCompacting tracks which NUMA nodes currently have a compaction in progress, so that a
	// concurrent call (e.g. from another plugin sharing this helper) targeting the same node is
	// skipped rather than duplicating the work. Entries are added before the compaction starts and
	// removed once it returns.
	numaCompacting   = make(map[int]struct{})
	numaCompactingMu sync.Mutex
)

// tryAcquireNumaCompacting marks a per-NUMA or global compaction atomically.
// Different NUMA nodes may proceed together; global compaction conflicts with every node.
func tryAcquireNumaCompacting(numaID int) bool {
	numaCompactingMu.Lock()
	defer numaCompactingMu.Unlock()
	if _, global := numaCompacting[GlobalNUMAID]; global || (numaID == GlobalNUMAID && len(numaCompacting) > 0) {
		return false
	}
	if _, ok := numaCompacting[numaID]; ok {
		return false
	}
	numaCompacting[numaID] = struct{}{}
	return true
}

// releaseNumaCompacting clears the in-progress mark for numaID.
func releaseNumaCompacting(numaID int) {
	numaCompactingMu.Lock()
	defer numaCompactingMu.Unlock()
	delete(numaCompacting, numaID)
}

// setHostMemCompact writes once to the selected kernel compaction knob.
func setHostMemCompact(node int) error {
	targetFile := hostMemNodePath + strconv.Itoa(node) + "/compact"
	if node == GlobalNUMAID {
		targetFile = filepath.Join(ProcFSRoot, "sys/vm/compact_memory")
	}
	// Both kernel knobs must already exist; never create or truncate a substitute.
	file, err := os.OpenFile(targetFile, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString("1")
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func calculateTHPOrder(basePageSize int, thpSize uint64) (int, error) {
	if basePageSize <= 0 {
		return 0, fmt.Errorf("invalid base page size %d", basePageSize)
	}

	baseSize := uint64(basePageSize)
	if thpSize < baseSize || thpSize%baseSize != 0 {
		return 0, fmt.Errorf("THP page size %d is not a multiple of base page size %d", thpSize, basePageSize)
	}
	pageCount := thpSize / baseSize
	if pageCount&(pageCount-1) != 0 {
		return 0, fmt.Errorf("THP page count %d is not a power of two", pageCount)
	}
	return bits.TrailingZeros64(pageCount), nil
}

// ReadTHPOrder returns the buddy allocation order corresponding to the kernel's transparent
// hugepage size and the current machine's base page size.
func ReadTHPOrder() (int, error) {
	cachedTHPOrderMu.Lock()
	defer cachedTHPOrderMu.Unlock()
	if cachedTHPOrder != nil {
		return *cachedTHPOrder, nil
	}

	data, err := os.ReadFile(THPSizeFilePath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", THPSizeFilePath, err)
	}
	thpSize, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || thpSize == 0 {
		return 0, fmt.Errorf("invalid THP page size %q", strings.TrimSpace(string(data)))
	}
	basePageSize := os.Getpagesize()
	order, err := calculateTHPOrder(basePageSize, thpSize)
	if err != nil {
		return 0, err
	}
	general.Infof("determined THP order %d (base page size %d bytes, THP page size %d bytes)",
		order, basePageSize, thpSize)
	cachedTHPOrder = &order
	return order, nil
}

// ReadNumaUnusableIndex reads the unusable index for the requested NUMA node, Normal zone, and
// allocation order. The kernel exposes the index in [0, 1]; this function returns the percentage
// form in [0, 100].
func ReadNumaUnusableIndex(numaID, order int) (float64, error) {
	data, err := os.ReadFile(UnusableIndexFilePath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", UnusableIndexFilePath, err)
	}
	return parseNumaUnusableIndex(string(data), numaID, order)
}

func parseNumaUnusableIndex(data string, numaID, order int) (float64, error) {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "Node" || fields[2] != "zone" || fields[3] != "Normal" {
			continue
		}

		nodeID, err := strconv.Atoi(strings.TrimSuffix(fields[1], ","))
		if err != nil || nodeID != numaID {
			continue
		}

		if order < 0 {
			return 0, fmt.Errorf("invalid negative order %d", order)
		}
		unusableIndexField := 4 + order
		if unusableIndexField >= len(fields) {
			return 0, fmt.Errorf("order %d is missing for NUMA %d Normal zone", order, numaID)
		}

		unusableIndex, err := strconv.ParseFloat(fields[unusableIndexField], 64)
		if err != nil || math.IsNaN(unusableIndex) || math.IsInf(unusableIndex, 0) ||
			unusableIndex < 0 || unusableIndex > 1 {
			return 0, fmt.Errorf("invalid unusable index %q for NUMA %d order %d",
				fields[unusableIndexField], numaID, order)
		}
		return unusableIndex * 100, nil
	}

	return 0, fmt.Errorf("NUMA %d Normal zone not found in %s", numaID, UnusableIndexFilePath)
}

// ReadNumaFreeMemorySizeAtOrAboveOrder reads /proc/buddyinfo and returns, in bytes, the total free
// memory in the requested NUMA node's Normal zone whose buddy order is at least minOrder.
func ReadNumaFreeMemorySizeAtOrAboveOrder(numaID, minOrder int) (uint64, error) {
	if minOrder < 0 {
		return 0, fmt.Errorf("invalid negative order %d", minOrder)
	}

	buddyInfoPath := filepath.Join(ProcFSRoot, buddyInfoFileName)
	data, err := os.ReadFile(buddyInfoPath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", buddyInfoPath, err)
	}
	return parseNumaFreeMemory(string(data), numaID, minOrder)
}

func parseNumaFreeMemory(data string, numaID, minOrder int) (uint64, error) {
	buddyInfoPath := filepath.Join(ProcFSRoot, buddyInfoFileName)
	if minOrder < 0 {
		return 0, fmt.Errorf("invalid negative order %d", minOrder)
	}
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "Node" || fields[2] != "zone" || fields[3] != "Normal" {
			continue
		}

		nodeID, err := strconv.Atoi(strings.TrimSuffix(fields[1], ","))
		if err != nil || nodeID != numaID {
			continue
		}

		orderCounts := fields[4:]
		if minOrder >= len(orderCounts) {
			return 0, fmt.Errorf("order %d is missing for NUMA %d Normal zone", minOrder, numaID)
		}

		var freeSize uint64
		pageSize := uint64(os.Getpagesize())
		for order := minOrder; order < len(orderCounts); order++ {
			blockCount, err := strconv.ParseUint(orderCounts[order], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid free block count %q for NUMA %d order %d",
					orderCounts[order], numaID, order)
			}
			freeSize += blockCount * pageSize * (uint64(1) << order)
		}
		return freeSize, nil
	}

	return 0, fmt.Errorf("NUMA %d Normal zone not found in %s", numaID, buddyInfoPath)
}

// NumaFragmentation keeps independent metric failures in one observation snapshot.
type NumaFragmentation struct {
	NUMAID           int
	UnusableIndex    float64
	UnusableIndexErr error
	FreeMemory       uint64
	FreeMemoryErr    error
}

// ReadNumaFragmentation reads each kernel file once for all requested NUMA nodes.
func ReadNumaFragmentation(numaIDs []int, order int) []NumaFragmentation {
	indexData, indexErr := os.ReadFile(UnusableIndexFilePath)
	buddyPath := filepath.Join(ProcFSRoot, buddyInfoFileName)
	buddyData, buddyErr := os.ReadFile(buddyPath)
	if indexErr != nil {
		indexErr = fmt.Errorf("read %s: %w", UnusableIndexFilePath, indexErr)
	}
	if buddyErr != nil {
		buddyErr = fmt.Errorf("read %s: %w", buddyPath, buddyErr)
	}
	indexText, buddyText := string(indexData), string(buddyData)
	results := make([]NumaFragmentation, 0, len(numaIDs))
	for _, id := range numaIDs {
		result := NumaFragmentation{NUMAID: id, UnusableIndexErr: indexErr, FreeMemoryErr: buddyErr}
		if indexErr == nil {
			result.UnusableIndex, result.UnusableIndexErr = parseNumaUnusableIndex(indexText, id, order)
		}
		if buddyErr == nil {
			result.FreeMemory, result.FreeMemoryErr = parseNumaFreeMemory(buddyText, id, order)
		}
		results = append(results, result)
	}
	return results
}

// discoverNumaKcompactdPids walks ProcFSRoot and records, per NUMA node, the pid of its kcompactd
// kernel thread (comm == "kcompactd<numaID>").
func discoverNumaKcompactdPids() map[int]int {
	result := make(map[int]int)

	dirEnts, err := os.ReadDir(ProcFSRoot)
	if err != nil {
		general.Errorf("failed to read %s: %v", ProcFSRoot, err)
		return result
	}

	for _, de := range dirEnts {
		pid, err := strconv.Atoi(de.Name())
		if err != nil || pid <= 0 {
			continue
		}

		b, err := os.ReadFile(filepath.Join(ProcFSRoot, de.Name(), "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(b))

		// kcompactd kernel threads are named "kcompactd<node>" (e.g. kcompactd0, kcompactd1).
		if !strings.HasPrefix(comm, commandKcompactd) {
			continue
		}
		numaID, err := strconv.Atoi(strings.TrimPrefix(comm, commandKcompactd))
		if err != nil || numaID < 0 {
			continue
		}
		result[numaID] = pid
	}

	return result
}

// ensureNumaKcompactdPids discovers the per-NUMA kcompactd pids once and caches them. Until the
// discovery finds at least one kcompactd thread it retries on every call, so a transient failure
// (or a not-yet-ready procfs) does not permanently leave the cache empty.
func ensureNumaKcompactdPids() {
	numaKcompactdPidMu.RLock()
	populated := len(numaKcompactdPid) > 0
	numaKcompactdPidMu.RUnlock()
	if populated {
		return
	}

	pids := discoverNumaKcompactdPids()
	if len(pids) == 0 {
		return
	}

	numaKcompactdPidMu.Lock()
	numaKcompactdPid = pids
	numaKcompactdPidMu.Unlock()
	general.Infof("discovered kcompactd pids per NUMA: %v", pids)
}

// readPidState returns the single-letter process state (e.g. "R", "S", "D") read from the State
// field of /proc/<pid>/status, and whether it was read successfully.
func readPidState(pid int) (string, bool) {
	b, err := os.ReadFile(filepath.Join(ProcFSRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return "", false
	}

	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "State:") {
			continue
		}
		// e.g. "State:\tD (disk sleep)" -> fields[1] == "D".
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			return fields[1], true
		}
	}
	return "", false
}

// IsNumaKcompactdBusy reports whether the kcompactd thread bound to numaID is currently busy doing
// compaction, i.e. it is in the R (running) or D (uninterruptible sleep) state. When the pid is
// unknown or its state cannot be read, it conservatively returns false so compaction is allowed.
func IsNumaKcompactdBusy(numaID int) bool {
	if numaID == GlobalNUMAID {
		numaKcompactdPidMu.RLock()
		ids := make([]int, 0, len(numaKcompactdPid))
		for id := range numaKcompactdPid {
			ids = append(ids, id)
		}
		numaKcompactdPidMu.RUnlock()
		for _, id := range ids {
			if IsNumaKcompactdBusy(id) {
				return true
			}
		}
		return false
	}
	numaKcompactdPidMu.RLock()
	pid, ok := numaKcompactdPid[numaID]
	numaKcompactdPidMu.RUnlock()
	if !ok {
		return false
	}

	state, ok := readPidState(pid)
	if !ok {
		return false
	}
	return state == "R" || state == "D"
}

// TryCompactNUMANode triggers node-level memory compaction for numaID unless that node's own
// kcompactd thread is currently busy (R/D state), in which case the node is skipped. It returns
// true if the sysfs write succeeded and false if it failed or the node was skipped (kcompactd busy,
// or another caller is already compacting this node). Emitting a metric is left to the caller so
// each plugin can use its own metric name and tags. The per-NUMA kcompactd pids are discovered
// lazily on first use (and retried until found), so callers do not have to prime them before the scan loop.
func TryCompactNUMANode(numaID int) bool {
	return CompactNUMANode(numaID).State == CompactionWriteReturned
}

// CompactionState describes the outcome of one attempt, not its fragmentation benefit.
type CompactionState string

const (
	CompactionNUMABusy      CompactionState = "numa_busy"
	CompactionKcompactdBusy CompactionState = "kcompactd_busy"
	CompactionWriteFailed   CompactionState = "write_failed"
	CompactionWriteReturned CompactionState = "write_returned"
)

// CompactionResult preserves the write error and duration. Cost is nil when no write was attempted.
type CompactionResult struct {
	State CompactionState
	Err   error
	Cost  *time.Duration
}

// CompactMemory performs one whole-node compaction with the shared guard and
// kcompactd checks. It does not synthesize per-NUMA outcomes from the global write.
func CompactMemory() CompactionResult {
	return CompactNUMANode(GlobalNUMAID)
}

// CompactNUMANode shares the compaction guard and kcompactd checks with existing callers.
// GlobalNUMAID performs one procfs write and excludes every per-NUMA attempt; an active
// per-NUMA attempt also excludes global compaction. Global scope checks all discovered
// kcompactd threads. Unknown/unreadable state retains the existing allow-attempt behavior.
// A returned write does not guarantee complete compaction or a fragmentation improvement.
func CompactNUMANode(numaID int) CompactionResult {
	if !tryAcquireNumaCompacting(numaID) {
		general.Infof("skip NUMA %d: a compaction is already in progress", numaID)
		return CompactionResult{State: CompactionNUMABusy}
	}
	defer releaseNumaCompacting(numaID)

	ensureNumaKcompactdPids()
	if IsNumaKcompactdBusy(numaID) {
		general.Infof("skip NUMA %d: kcompactd is busy (R/D state)", numaID)
		return CompactionResult{State: CompactionKcompactdBusy}
	}

	start := time.Now()
	err := CompactMemoryNodeFn(numaID)
	cost := time.Since(start)
	if err != nil {
		general.Errorf("compact NUMA %d failed: %v", numaID, err)
		return CompactionResult{State: CompactionWriteFailed, Err: err, Cost: &cost}
	}
	return CompactionResult{State: CompactionWriteReturned, Cost: &cost}
}

// ResetKcompactdPidsForTest clears the discovered kcompactd pid cache so tests can start from a
// known-empty state. It is intended for use by tests only.
func ResetKcompactdPidsForTest() {
	numaKcompactdPidMu.Lock()
	defer numaKcompactdPidMu.Unlock()
	numaKcompactdPid = make(map[int]int)
}

// ResetTHPOrderForTest clears the cached THP order. It is intended for use by tests only.
func ResetTHPOrderForTest() {
	cachedTHPOrderMu.Lock()
	defer cachedTHPOrderMu.Unlock()
	cachedTHPOrder = nil
}
