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

package qrm

import (
	"testing"

	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	"github.com/kubewharf/katalyst-core/pkg/config"
)

func TestMemoryInitializerPreservesComponent(t *testing.T) {
	t.Parallel()
	conf := config.NewConfiguration()
	conf.MemoryQRMPluginConfig.PolicyName = "wrapped-policy"
	policy := conf.MemoryQRMPluginConfig.PolicyName
	previous, existed := memoryPolicyInitializers.Load(policy)
	component := &agent.ComponentStub{}
	memoryPolicyInitializers.Store(policy, agent.InitFunc(func(*agent.GenericContext, *config.Configuration, interface{}, string) (bool, agent.Component, error) {
		return true, component, nil
	}))
	defer func() {
		if existed {
			memoryPolicyInitializers.Store(policy, previous)
		} else {
			memoryPolicyInitializers.Delete(policy)
		}
	}()
	// Dispatch must not access configuration watchers on the policy's behalf.
	needToRun, actual, err := InitQRMMemoryPlugins(nil, conf, nil, QRMPluginNameMemory)
	if err != nil || !needToRun {
		t.Fatalf("memory initialization: needToRun=%v error=%v", needToRun, err)
	}
	if actual != component {
		t.Fatal("memory initializer must return the policy component without wrapping it")
	}
}
