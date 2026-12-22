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
package provisionassembler

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	configapi "github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/advisorsvc"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/commonstate"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/metacache"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/cpu/cputypes"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/plugin/qosaware/resource/cpu/region"
	"github.com/kubewharf/katalyst-core/pkg/agent/sysadvisor/types"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation/finders"
	"github.com/kubewharf/katalyst-core/pkg/agent/utilcomponent/featuregatenegotiation/finders/feature_cpu"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

func TestSharedOverlapProvision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scope                 int
		quota                 bool
		requirement, wantSize int
		wantQuota             float64
		ratio                 float64
		hard, constrained     bool
	}{
		{-1, false, 4, 20, -1, 0, false, false},
		{-1, false, 16, 8, -1, 0, false, false},
		{-1, true, 16, 8, -1, 0, false, false},
		{0, false, 16, 8, -1, 0, false, false},
		{0, true, 16, 24, 8, 0, false, false},
		{0, true, 16, 12, 8, .5, false, false},
		{0, true, 16, 8, 8, 0, true, false},
		{0, true, 16, 8, 8, 0, false, true},
	} {
		tc := tc
		t.Run(fmt.Sprintf("scope%d-quota%v-demand%d-ratio%g-hard%v-constraint%v", tc.scope, tc.quota, tc.requirement, tc.ratio, tc.hard, tc.constrained), func(t *testing.T) {
			t.Parallel()
			conf := generateTestConf(t, true, "")
			d := conf.GetDynamicConfiguration()
			d.AllowSharedCoresOverlapReclaimedCores = true
			d.FillDefaultSharePoolWithNonReclaimCPUs = false
			d.ReclaimedCPUMaxRatio = tc.ratio
			d.EnableRampUpReclaimHardPartition = tc.hard
			constraint := cputypes.ReclaimConstraintNone
			if tc.constrained {
				constraint = cputypes.ReclaimConstraintReservedFloor
			}
			reader := metacache.NewDummyMetaCacheImp()
			require.NoError(t, reader.SetResourcePackageConfig(types.ResourcePackageConfig{}))
			gates := map[string]*advisorsvc.FeatureGate{}
			if tc.quota {
				gates[feature_cpu.NegotiationFeatureGateQuotaCtrlKnob] = &advisorsvc.FeatureGate{Name: feature_cpu.NegotiationFeatureGateQuotaCtrlKnob}
			}
			require.NoError(t, reader.SetSupportedWantedFeatureGates(finders.FeatureGateTypeCPU, gates))
			r := NewFakeRegion("share", configapi.QoSRegionTypeShare, commonstate.PoolNameShare)
			r.controlKnob = types.ControlKnob{configapi.ControlKnobNonReclaimedCPURequirement: {Value: float64(tc.requirement)}}
			r.podsRequest = 20
			r.bindingNumas = machine.NewCPUSet(0)
			r.isNumaBinding = tc.scope == 0
			regions := map[string]region.QoSRegion{"share": r}
			nonBinding := machine.NewCPUSet()
			if tc.scope == -1 {
				nonBinding = machine.NewCPUSet(0)
			}
			ms := newTestMetaServer(map[int]int{0: 24}, 2)
			emitter := newRecordingInt64Emitter()
			a := NewProvisionAssemblerCommon(conf, nil, reader, ms, emitter)
			result, err := a.AssembleProvision(ProvisionContext{ReclaimConstraint: constraint, DynamicConfiguration: d, Snapshot: Snapshot{RegionMap: regions, AllowSharedCoresOverlapReclaimedCores: true, NUMAAvailable: map[int]int{0: 24}, ReservedForReclaim: map[int]int{0: 4}, NonBindingNumas: nonBinding}})
			require.NoError(t, err)
			reclaim := result.PoolEntries[commonstate.PoolNameReclaim][tc.scope]
			overlap := result.GetPoolOverlapInfo(commonstate.PoolNameReclaim, tc.scope)[commonstate.PoolNameShare]
			require.Equal(t, tc.wantSize, reclaim.Size+overlap)
			require.Equal(t, tc.wantQuota, reclaim.Quota)
			require.Equal(t, 24, result.PoolEntries[commonstate.PoolNameShare][tc.scope].Size)
			if tc.scope == 0 && tc.quota && tc.wantSize == 24 && tc.wantQuota == 8 {
				_, violated := emitter.values[metricReclaimInvariantViolationTotal]
				require.False(t, violated, "quota=8 with 24 overlap CPUs must not emit quota_gt_size")
			}
		})
	}
}
