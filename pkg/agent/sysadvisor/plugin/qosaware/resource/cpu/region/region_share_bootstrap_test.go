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

package region

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/options"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/metaserver"
	metaagent "github.com/kubewharf/katalyst-core/pkg/metaserver/agent"
	"github.com/kubewharf/katalyst-core/pkg/metaserver/agent/pod"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestSharedRequestBootstrap(t *testing.T) {
	t.Parallel()
	conf, err := options.NewOptions().Config()
	require.NoError(t, err)
	d := conf.GetDynamicConfiguration()
	d.AllowSharedCoresOverlapReclaimedCores = true
	cache := metacache.NewDummyMetaCacheImp()
	require.NoError(t, cache.SetPoolInfo(commonstate.PoolNameShare, &types.PoolInfo{TopologyAwareAssignments: types.TopologyAwareAssignment{0: machine.MustParse("0-23")}}))
	require.NoError(t, cache.SetPoolInfo(commonstate.PoolNameReclaim, &types.PoolInfo{TopologyAwareAssignments: types.TopologyAwareAssignment{0: machine.MustParse("0-19")}}))
	ms := &metaserver.MetaServer{MetaAgent: &metaagent.MetaAgent{PodFetcher: &pod.PodFetcherStub{PodList: []*v1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: "pod"}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "container", Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("20146m")}}}}}}}}}}
	makeRegion := func() *QoSRegionShare {
		return &QoSRegionShare{QoSRegionBase: &QoSRegionBase{
			name: "share-region", ownerPoolName: commonstate.PoolNameShare, conf: conf, metaReader: cache, metaServer: ms,
			podSet: map[string]sets.String{"pod": sets.NewString("container")}, bindingNumas: machine.NewCPUSet(0),
			isQuotaCtrlKnobEnabled: func(metacache.MetaReader) (bool, error) { return false, nil },
			ResourceEssentials:     types.ResourceEssentials{DynamicConfiguration: d},
		}}
	}
	// A fresh region starts at ceil(request)=21, not share minus reclaim=4.
	first := makeRegion()
	knobs := first.getEffectiveControlKnobs()
	require.Equal(t, float64(21), knobs[configapi.ControlKnobNonReclaimedCPURequirement].Value)
	require.NoError(t, cache.SetRegionInfo("share-region", &types.RegionInfo{RegionName: "share-region", ControlKnobMap: types.ControlKnob{configapi.ControlKnobNonReclaimedCPURequirement: {Value: 4}}}))
	// Reconstructing the region with a live cached knob retains that knob.
	rebuilt := makeRegion()
	knobs = rebuilt.getEffectiveControlKnobs()
	require.Equal(t, float64(4), knobs[configapi.ControlKnobNonReclaimedCPURequirement].Value)
}
