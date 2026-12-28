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

package fragmem

const (
	fragScoreMin      = 60.0
	fragScoreMax      = 100.0
	// fragScoreMax is also the disable sentinel: memFragScoreAsync values that
	// clamp to it (~100) disable user-space memory compaction.
	fragScoreDisable  = 100
	minFragScoreGap   = 8
	delayCompactTimes = 10
	sleepCompactTime  = 10
	minHostLoad       = 100
)

const (
	metricNameMemoryCompaction          = "async_handler_memory_compaction"
	metricNameVMCompactionProactiveness = "async_handler_vm_compaction_proactiveness"
)
