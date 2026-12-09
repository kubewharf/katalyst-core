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

import (
	coreconfig "github.com/kubewharf/katalyst-core/pkg/config"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

// SetVMCompactionProactiveness translates the dynamic configuration into an optional
// target. The parameter manager does not read dynamic configuration itself.
func SetVMCompactionProactiveness(_ *coreconfig.Configuration, _ interface{}, dynamicConf *dynamicconfig.DynamicAgentConfiguration,
	emitter metrics.MetricEmitter, metaServer *metaserver.MetaServer,
) {
	if metaServer == nil || metaServer.NodeParameterManager == nil {
		return
	}
	// Missing configuration removes only the baseline; an explicit zero is valid.
	// The manager retains active leases but rejects renewal without a baseline.
	var target *int64
	if dynamicConf != nil {
		conf := dynamicConf.GetDynamicConfiguration()
		if conf != nil && conf.FragMemConfiguration != nil {
			target = conf.VMCompactionProactiveness
		}
	}
	service := metaServer.NodeParameterManager.Proactiveness()
	if err := service.UpdateBaseline(target); err != nil {
		general.Errorf("update proactiveness configuration failed: %v", err)
	}
	// Observe the actual value even when the baseline is absent or rejected.
	// Get does not renew leases or apply the target registered above.
	snapshot, err := service.Get("")
	if err != nil {
		general.Errorf("read vm.compaction_proactiveness failed: %v", err)
		return
	}
	if emitter != nil {
		_ = emitter.StoreInt64(metricNameVMCompactionProactiveness, int64(snapshot.Actual), metrics.MetricTypeNameRaw)
	}
}
