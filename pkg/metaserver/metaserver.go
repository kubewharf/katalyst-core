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

// Package metaserver is the package that contains those implementations to
// obtain metadata in the specific node, any other component wants to get
// those data should import this package rather than get directly.
package metaserver // import "github.com/kubewharf/katalyst-core/pkg/metaserver"

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/kubewharf/katalyst-core/pkg/client"
	pkgconfig "github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/external"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/kcc"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/nodeparameter"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/npd"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/resourcepackage"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

// MetaServer is used to fetch metadata that other components may need to obtain,
// such as. dynamic configurations, pods or nodes running in agent, metrics info and so on.
type MetaServer struct {
	start bool
	sync.Mutex

	*agent.MetaAgent
	kcc.ConfigurationManager
	spd.ServiceProfilingManager
	resourcepackage.ResourcePackageManager
	external.ExternalManager
	npd.NPDFetcher
	NodeParameterManager nodeparameter.Manager
}

// NewMetaServer returns the instance of MetaServer.
func NewMetaServer(clientSet *client.GenericClientSet, emitter metrics.MetricEmitter, conf *pkgconfig.Configuration) (*MetaServer, error) {
	metaAgent, err := agent.NewMetaAgent(conf, clientSet, emitter)
	if err != nil {
		return nil, err
	}

	// make sure meta server checkpoint directory already exist
	err = os.MkdirAll(conf.CheckpointManagerDir, os.FileMode(0o755))
	if err != nil {
		return nil, fmt.Errorf("initializes meta server checkpoint dir failed: %s", err)
	}

	var configurationManager kcc.ConfigurationManager
	if !conf.ConfigDisableDynamic {
		configurationManager, err = kcc.NewDynamicConfigManager(clientSet, emitter,
			metaAgent.CNCFetcher, conf)
		if err != nil {
			return nil, err
		}
	} else {
		configurationManager = &kcc.DummyConfigurationManager{}
	}

	spdFetcher, err := spd.NewSPDFetcher(clientSet, emitter, metaAgent.CNCFetcher, conf)
	if err != nil {
		return nil, fmt.Errorf("initializes spd fetcher failed: %s", err)
	}

	var npdFetcher npd.NPDFetcher
	if conf.EnableNPDFetcher {
		npdFetcher, err = npd.NewNPDFetcher(clientSet, metaAgent.CNCFetcher, conf, emitter)
		if err != nil {
			return nil, fmt.Errorf("initializes npd fetcher failed: %s", err)
		}
	} else {
		npdFetcher = npd.NewDummyNPDFetcher()
	}

	return &MetaServer{
		MetaAgent:               metaAgent,
		ConfigurationManager:    configurationManager,
		ServiceProfilingManager: spd.NewServiceProfilingManager(spdFetcher),
		ExternalManager:         external.InitExternalManager(metaAgent.PodFetcher),
		ResourcePackageManager:  resourcepackage.NewResourcePackageManager(npdFetcher),
		NPDFetcher:              npdFetcher,
		NodeParameterManager:    nodeparameter.NewManager(),
	}, nil
}

func (m *MetaServer) SetPodFetcher(podFetcher pod.PodFetcher) {
	if m == nil {
		return
	}

	if m.MetaAgent != nil {
		m.MetaAgent.SetPodFetcher(podFetcher)
	}

	if m.ExternalManager != nil {
		m.ExternalManager.SetPodFetcher(podFetcher)
	}
}

func (m *MetaServer) Run(ctx context.Context) {
	m.Lock()
	if m.start {
		m.Unlock()
		return
	}
	m.start = true

	go m.MetaAgent.Run(ctx)
	go m.ConfigurationManager.Run(ctx)
	go m.ServiceProfilingManager.Run(ctx)
	go m.ExternalManager.Run(ctx)
	m.Unlock()
	if m.NodeParameterManager != nil {
		m.NodeParameterManager.Run(ctx)
	}
	<-ctx.Done()
}

func (m *MetaServer) SetServiceProfilingManager(manager spd.ServiceProfilingManager) error {
	m.Lock()
	defer m.Unlock()
	if m.start {
		return fmt.Errorf("meta agent has already started, not allowed to set implementations")
	}

	m.ServiceProfilingManager = manager
	return nil
}

func (m *MetaServer) SetResourcePackageManager(manager resourcepackage.ResourcePackageManager) error {
	m.Lock()
	defer m.Unlock()
	if m.start {
		return fmt.Errorf("meta agent has already started, not allowed to set implementations")
	}

	m.ResourcePackageManager = manager
	return nil
}
