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
	"bytes"
	"regexp"
	"strconv"
	"strings"
)

type NormalZoneInfo struct {
	Node         int64
	Free         uint64
	Min          uint64
	Low          uint64
	High         uint64
	FileInactive uint64
	// FreeValid reports successful parsing of Free, including a valid zero.
	// Missing or malformed free counters must not be treated as exhausted memory.
	FreeValid bool
	// MinValid reports successful parsing of Min, including a valid zero.
	// An unknown min watermark cannot establish free-below-min pressure.
	MinValid bool
	// LowValid distinguishes a parsed zero watermark from a missing value.
	LowValid bool
	// SlabReclaimable is nr_slab_reclaimable in pages for the entire NUMA node.
	// It comes from the per-node stats in /proc/zoneinfo, not the Normal zone.
	SlabReclaimable uint64
}

var nodeZoneRE = regexp.MustCompile(`(\d+), zone\s+(\w+)`)

func parseNormalZoneInfo(zoneInfoData []byte) ([]NormalZoneInfo, error) {
	var zoneInfo []NormalZoneInfo
	zoneInfoBlocks := bytes.Split(zoneInfoData, []byte("\nNode"))
	nodeSlab := make(map[int64]uint64)

	for _, block := range zoneInfoBlocks {
		block = bytes.TrimSpace(block)
		if len(block) == 0 {
			continue
		}

		lines := strings.Split(string(block), "\n")
		nodeZone := nodeZoneRE.FindStringSubmatch(lines[0])
		if nodeZone == nil {
			continue
		}
		node, err := strconv.ParseInt(nodeZone[1], 10, 64)
		if err != nil {
			continue
		}
		normal := nodeZone[2] == "Normal"
		zone := NormalZoneInfo{Node: node}
		perNode := false
		for _, line := range lines[1:] {
			parts := strings.Fields(line)
			if len(parts) < 2 {
				continue
			}
			switch parts[0] {
			case "per-node":
				perNode = parts[1] == "stats"
				continue
			case "pages":
				perNode = false // the zone's watermark section follows per-node stats
				if normal && len(parts) > 2 && parts[1] == "free" {
					free, err := strconv.ParseUint(parts[2], 10, 64)
					zone.Free, zone.FreeValid = free, err == nil
				}
				continue
			}
			if perNode {
				if parts[0] == "nr_slab_reclaimable" {
					if slab, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
						nodeSlab[node] = slab
					}
				}
				continue
			}
			if !normal {
				continue
			}
			switch parts[0] {
			case "nr_free_pages":
				if free, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
					zone.Free, zone.FreeValid = free, true
				}
			case "min":
				min, err := strconv.ParseUint(parts[1], 10, 64)
				zone.Min, zone.MinValid = min, err == nil
			case "low":
				low, err := strconv.ParseUint(parts[1], 10, 64)
				zone.Low, zone.LowValid = low, err == nil
			case "high":
				zone.High = StringToUint64(parts[1])
			case "nr_zone_inactive_file":
				zone.FileInactive = StringToUint64(parts[1])
			}
		}
		if normal {
			zoneInfo = append(zoneInfo, zone)
		}
	}
	for i := range zoneInfo {
		zoneInfo[i].SlabReclaimable = nodeSlab[zoneInfo[i].Node]
	}
	return zoneInfo, nil
}

func StringToUint64(s string) uint64 {
	uintValue, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return uintValue
}

// IndexNormalZoneInfoByNode indexes the Normal zone info of every NUMA node by
// node id. Nodes reported without a parsed node id are skipped, so callers can
// treat a missing key as "watermark unknown" and fall back safely.
func IndexNormalZoneInfoByNode(infos []NormalZoneInfo) map[int]NormalZoneInfo {
	result := make(map[int]NormalZoneInfo, len(infos))
	for _, info := range infos {
		if info.Node < 0 {
			continue
		}
		result[int(info.Node)] = info
	}
	return result
}
