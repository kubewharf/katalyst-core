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

package metaserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	internalfake "github.com/kubewharf/katalyst-api/pkg/client/clientset/versioned/fake"
	"github.com/kubewharf/katalyst-core/pkg/client"
	"github.com/kubewharf/katalyst-core/pkg/config"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/cnr"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/metric"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/node"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/external"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/external/cgroupid"
	dynamicconfig "github.com/kubewharf/katalyst-core/pkg/metaserver/kcc"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/nodeparameter/proactiveness"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/npd"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/resourcepackage"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/spd"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/external/network"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func generateTestConfiguration(t *testing.T) *config.Configuration {
	testConfiguration := config.NewConfiguration()
	require.NotNil(t, testConfiguration)
	return testConfiguration
}

func generateTestMetaServer(clientSet *client.GenericClientSet, conf *config.Configuration) *MetaServer {
	return &MetaServer{
		MetaAgent: &agent.MetaAgent{
			PodFetcher: &pod.PodFetcherStub{},
			NodeFetcher: node.NewRemoteNodeFetcher(conf.BaseConfiguration, conf.NodeConfiguration,
				clientSet.KubeClient.CoreV1().Nodes()),
			CNRFetcher: cnr.NewCachedCNRFetcher(conf.BaseConfiguration, conf.CNRConfiguration,
				clientSet.InternalClient.NodeV1alpha1().CustomNodeResources()),
			MetricsFetcher: metric.NewMetricsFetcher(conf.BaseConfiguration, conf.MetricConfiguration,
				metrics.DummyMetrics{}, &pod.PodFetcherStub{}, &machine.KatalystMachineInfo{}),
			AgentConf: conf.MetaServerConfiguration.AgentConfiguration,
		},
		NPDFetcher:              npd.NewDummyNPDFetcher(),
		ConfigurationManager:    &dynamicconfig.DummyConfigurationManager{},
		ServiceProfilingManager: &spd.DummyServiceProfilingManager{},
		ExternalManager:         &external.DummyExternalManager{},
		ResourcePackageManager:  resourcepackage.NewResourcePackageManager(npd.NewDummyNPDFetcher()),
	}
}

func TestMetaServer_Run(t *testing.T) {
	t.Parallel()

	genericClient := &client.GenericClientSet{
		KubeClient:     fake.NewSimpleClientset(),
		InternalClient: internalfake.NewSimpleClientset(),
		DynamicClient:  dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
	conf := generateTestConfiguration(t)
	meta := generateTestMetaServer(genericClient, conf)

	meta.Lock()
	assert.False(t, meta.start)
	meta.Unlock()

	go meta.Run(context.Background())

	time.Sleep(10 * time.Millisecond)

	meta.Lock()
	assert.True(t, meta.start)
	meta.Unlock()
}

type testNodeParameterManager struct {
	entered chan struct{}
	release chan struct{}
}

func (m *testNodeParameterManager) Proactiveness() proactiveness.Service { return nil }
func (m *testNodeParameterManager) Run(ctx context.Context) {
	close(m.entered)
	<-ctx.Done()
	<-m.release
}

func TestMetaServerWaitsForNodeParameterShutdown(t *testing.T) {
	t.Parallel()
	genericClient := &client.GenericClientSet{
		KubeClient: fake.NewSimpleClientset(), InternalClient: internalfake.NewSimpleClientset(),
		DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
	meta := generateTestMetaServer(genericClient, generateTestConfiguration(t))
	parameterManager := &testNodeParameterManager{entered: make(chan struct{}), release: make(chan struct{})}
	meta.NodeParameterManager = parameterManager
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { meta.Run(ctx); close(done) }()
	select {
	case <-parameterManager.entered:
	case <-time.After(time.Second):
		t.Fatal("node parameter manager did not start")
	}
	cancel()
	select {
	case <-done:
		t.Fatal("MetaServer returned before parameter shutdown")
	case <-time.After(20 * time.Millisecond):
	}
	close(parameterManager.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("MetaServer did not finish")
	}
}

func TestMetaServer_SetServiceProfilingManager(t *testing.T) {
	t.Parallel()

	genericClient := &client.GenericClientSet{
		KubeClient:     fake.NewSimpleClientset(),
		InternalClient: internalfake.NewSimpleClientset(),
		DynamicClient:  dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
	conf := generateTestConfiguration(t)
	meta := generateTestMetaServer(genericClient, conf)

	err := meta.SetServiceProfilingManager(&spd.DummyServiceProfilingManager{})
	assert.NoError(t, err)

	go meta.Run(context.Background())

	time.Sleep(3 * time.Second)

	err = meta.SetServiceProfilingManager(&spd.DummyServiceProfilingManager{})
	assert.Error(t, err)
}

func TestMetaServer_SetPodFetcher(t *testing.T) {
	t.Parallel()

	meta := &MetaServer{
		MetaAgent: &agent.MetaAgent{
			PodFetcher: &pod.PodFetcherStub{},
		},
		ExternalManager: &recordingExternalManager{
			CgroupIDManager: &recordingCgroupIDManager{},
		},
	}
	newPodFetcher := &pod.PodFetcherStub{}

	meta.SetPodFetcher(newPodFetcher)

	assert.Same(t, newPodFetcher, meta.MetaAgent.PodFetcher)
	assert.Same(t, newPodFetcher, meta.ExternalManager.(*recordingExternalManager).CgroupIDManager.(*recordingCgroupIDManager).podFetcher)
}

type recordingExternalManager struct {
	cgroupid.CgroupIDManager
	network.NetworkManager
}

func (r *recordingExternalManager) CheckSupportRDT() (bool, error) { return false, nil }
func (r *recordingExternalManager) InitRDT() error                 { return nil }
func (r *recordingExternalManager) ApplyTasks(string, []string) error {
	return nil
}
func (r *recordingExternalManager) ApplyCAT(string, map[int]uint64) error { return nil }
func (r *recordingExternalManager) ApplyMBA(string, map[int]int) error    { return nil }
func (r *recordingExternalManager) RunClosResourceUpdate(_ string, update func() (bool, error)) error {
	_, err := update()
	return err
}
func (r *recordingExternalManager) InvalidateClos(string) {}
func (r *recordingExternalManager) Run(context.Context)   {}

type recordingCgroupIDManager struct {
	podFetcher pod.PodFetcher
}

func (r *recordingCgroupIDManager) Run(context.Context) {}

func (r *recordingCgroupIDManager) SetPodFetcher(podFetcher pod.PodFetcher) {
	r.podFetcher = podFetcher
}

func (r *recordingCgroupIDManager) GetCgroupIDForContainer(string, string) (uint64, error) {
	return 0, nil
}

func (r *recordingCgroupIDManager) ListCgroupIDsForPod(string) ([]uint64, error) {
	return nil, nil
}
