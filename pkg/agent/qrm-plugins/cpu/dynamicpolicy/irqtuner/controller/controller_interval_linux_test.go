//go:build linux
// +build linux

/*
Copyright 2026 The Katalyst Authors.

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

package controller

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/mockey"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubewharf/katalyst-api/pkg/apis/config/v1alpha1"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/cpu/dynamicpolicy/irqtuner/config"
	metricUtil "github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/config/agent"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/machine"
)

var irqControllerTestMu sync.Mutex

type irqTuningStatusTestMetrics struct {
	metrics.DummyMetrics
	storeInt64 func(string, int64, metrics.MetricTypeName, ...metrics.MetricTag) error
}

func (m *irqTuningStatusTestMetrics) StoreInt64(key string, value int64, metricType metrics.MetricTypeName, tags ...metrics.MetricTag) error {
	return m.storeInt64(key, value, metricType, tags...)
}

func testPeriodicTuningConfigReconciled(t *testing.T) {
	t.Helper()
	tests := []struct {
		name          string
		discoveryFail bool
		uninitialized bool
		changeConfig  bool
		rebuildFail   bool
		enableTuner   bool
	}{
		{name: "discovery failure", discoveryFail: true},
		{name: "waiting for initial discovery", uninitialized: true},
		{name: "rebuild fails while tuner disabled", changeConfig: true, rebuildFail: true},
		{name: "rebuild fails while tuner enabled", changeConfig: true, rebuildFail: true, enableTuner: true},
		{name: "rebuild succeeds while tuner disabled", changeConfig: true},
		{name: "no config rebuild required"},
		{name: "later statistics error does not invalidate reconciliation", changeConfig: true, enableTuner: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			irqControllerTestMu.Lock()
			defer irqControllerTestMu.Unlock()

			oldConf := config.NewConfiguration()
			conf := config.NewConfiguration()
			conf.EnableIrqTuning = tt.enableTuner
			if tt.changeConfig {
				conf.NormalThroughputNics = []config.NicInfo{{NicName: "eth0"}}
			}
			statusMetrics := 0
			emitter := &irqTuningStatusTestMetrics{
				storeInt64: func(key string, value int64, metricType metrics.MetricTypeName, tags ...metrics.MetricTag) error {
					if key == metricUtil.MetricNameIrqTuningEnabled {
						statusMetrics++
						require.Equal(t, metrics.MetricTypeNameRaw, metricType)
						if tt.enableTuner {
							require.Equal(t, int64(1), value)
							require.Equal(t, []metrics.MetricTag{{Key: "enabled", Val: "1"}}, tags)
						} else {
							require.Equal(t, int64(0), value)
							require.Equal(t, []metrics.MetricTag{{Key: "enabled", Val: "0"}}, tags)
						}
					}
					return nil
				},
			}
			ic := &IrqTuningController{conf: conf, emitter: emitter}
			nic := &machine.NicBasicInfo{InterfaceInfo: machine.InterfaceInfo{Name: "eth0", IfIndex: 3}}
			if !tt.uninitialized {
				ic.Nics = []*NicIrqTuningManager{{NicInfo: &NicInfo{NicBasicInfo: nic}}}
			}
			var discoveryErr error
			if tt.discoveryFail {
				discoveryErr = errors.New("discovery failed")
			}
			discovery := mockey.Mock((*IrqTuningController).syncNics).IncludeCurrentGoRoutine().Return(nil, false, discoveryErr).Build()
			defer discovery.UnPatch()
			var rebuildErr error
			if tt.rebuildFail {
				rebuildErr = errors.New("rebuild failed")
			}
			rebuild := mockey.Mock((*IrqTuningController).updateNicIrqTuningManagers).IncludeCurrentGoRoutine().Return(rebuildErr).Build()
			defer rebuild.UnPatch()
			disable := mockey.Mock((*IrqTuningController).disableIrqTuning).IncludeCurrentGoRoutine().Return().Build()
			defer disable.UnPatch()
			stats := mockey.Mock((*IrqTuningController).updateIndicatorsStats).IncludeCurrentGoRoutine().Return(nil, errors.New("statistics failed")).Build()
			defer stats.UnPatch()
			policyMetric := mockey.Mock((*IrqTuningController).emitIrqTuningPolicy).IncludeCurrentGoRoutine().Return().Build()
			defer policyMetric.UnPatch()
			affinityMetric := mockey.Mock((*IrqTuningController).emitNicsIrqAffinityPolicy).IncludeCurrentGoRoutine().Return().Build()
			defer affinityMetric.UnPatch()
			nicMetric := mockey.Mock((*IrqTuningController).emitNics).IncludeCurrentGoRoutine().Return().Build()
			defer nicMetric.UnPatch()

			reconciled := ic.periodicTuning(oldConf)
			require.Equal(t, !tt.discoveryFail && !tt.uninitialized && !tt.rebuildFail, reconciled)
			if tt.discoveryFail || tt.uninitialized || !tt.changeConfig {
				require.Zero(t, rebuild.Times())
			} else {
				require.Equal(t, 1, rebuild.Times())
			}
			if tt.discoveryFail || tt.uninitialized || (tt.rebuildFail && tt.enableTuner) {
				require.Zero(t, statusMetrics)
				require.Zero(t, disable.Times())
			} else {
				require.Equal(t, 1, statusMetrics)
				if tt.enableTuner {
					require.Zero(t, disable.Times())
				} else {
					require.Equal(t, 1, disable.Times())
				}
			}
			if tt.enableTuner && !tt.rebuildFail {
				require.Equal(t, 1, stats.Times())
			} else {
				require.Zero(t, stats.Times())
			}
		})
	}
}

func testIrqTuningControllerRunPreservesConfigAcrossIntervalChanges(t *testing.T) {
	t.Helper()

	newConfig := func(interval int, nics []config.NicInfo, policy config.NicAffinitySocketsPolicy) *config.IrqTuningConfig {
		conf := config.NewConfiguration()
		conf.Interval = interval
		conf.NormalThroughputNics = nics
		conf.NicAffinitySocketsPolicy = policy
		return conf
	}
	nics := []config.NicInfo{{NicName: "eth0"}, {NicName: "eth1"}}
	tests := []struct {
		name           string
		configs        []*config.IrqTuningConfig
		failedAttempts int
	}{
		{
			name: "interval and NIC list",
			configs: []*config.IrqTuningConfig{
				newConfig(60, nics, config.OverallNicsBalanceAllSockets),
			},
		},
		{
			name: "interval and socket affinity policy",
			configs: []*config.IrqTuningConfig{
				newConfig(60, nil, config.NicPhysicalTopoBindNuma),
			},
		},
		{
			name: "interval only",
			configs: []*config.IrqTuningConfig{
				newConfig(60, nil, config.OverallNicsBalanceAllSockets),
			},
		},
		{
			name: "consecutive interval resets retain original configuration",
			configs: []*config.IrqTuningConfig{
				newConfig(30, []config.NicInfo{{NicName: "eth0"}}, config.OverallNicsBalanceAllSockets),
				newConfig(60, nics, config.NicPhysicalTopoBindNuma),
			},
		},
		{
			name: "latest configuration wins after reset",
			configs: []*config.IrqTuningConfig{
				newConfig(60, []config.NicInfo{{NicName: "eth0"}}, config.OverallNicsBalanceAllSockets),
				newConfig(60, nics, config.NicPhysicalTopoBindNuma),
			},
		},
		{
			name: "retry after interval reset",
			configs: []*config.IrqTuningConfig{
				newConfig(60, nics, config.OverallNicsBalanceAllSockets),
			},
			failedAttempts: 2,
		},
		{
			name: "retry without interval reset",
			configs: []*config.IrqTuningConfig{
				newConfig(5, nics, config.OverallNicsBalanceAllSockets),
			},
			failedAttempts: 1,
		},
		{
			name: "newer config arrives during retry",
			configs: []*config.IrqTuningConfig{
				newConfig(60, []config.NicInfo{{NicName: "eth0"}}, config.OverallNicsBalanceAllSockets),
				newConfig(60, []config.NicInfo{{NicName: "eth0"}}, config.OverallNicsBalanceAllSockets),
				newConfig(60, nics, config.NicPhysicalTopoBindNuma),
			},
			failedAttempts: 1,
		},
		{
			name: "NIC list without interval change",
			configs: []*config.IrqTuningConfig{
				newConfig(5, nics, config.OverallNicsBalanceAllSockets),
			},
		},
	}

	// Serialize process-wide patches with the other controller mock scenarios.
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			irqControllerTestMu.Lock()
			defer irqControllerTestMu.Unlock()

			initial := newConfig(5, nil, config.OverallNicsBalanceAllSockets)
			ic := &IrqTuningController{conf: initial, agentConf: agent.NewAgentConfiguration()}
			stopCh := make(chan struct{})
			syncCalls, tuningCalls := 0, 0
			var periods []time.Duration

			setDynamicConfig := func() {
				index := syncCalls
				if index >= len(tt.configs) {
					index = len(tt.configs) - 1
				}
				desired := tt.configs[index]
				dynamic := ic.agentConf.GetDynamicConfiguration().IRQTuningConfiguration
				dynamic.TuningInterval = desired.Interval
				dynamic.NormalThroughputNics = nil
				for _, nic := range desired.NormalThroughputNics {
					dynamic.NormalThroughputNics = append(dynamic.NormalThroughputNics, nic.NicName)
				}
				dynamic.NICAffinityPolicy = v1alpha1.NICAffinityPolicyOverallBalance
				if desired.NicAffinitySocketsPolicy == config.NicPhysicalTopoBindNuma {
					dynamic.NICAffinityPolicy = v1alpha1.NICAffinityPolicyPhysicalTopo
				}
				syncCalls++
			}

			var lastReconciledConf *config.IrqTuningConfig
			successfulAttempts := 0
			tuningMock := mockey.Mock((*IrqTuningController).periodicTuning).IncludeCurrentGoRoutine().To(func(ic *IrqTuningController, oldConf *config.IrqTuningConfig) bool {
				tuningCalls++
				if successfulAttempts == 0 {
					require.Same(t, initial, oldConf, "retain the original configuration until reconciliation succeeds")
				} else {
					require.Same(t, lastReconciledConf, oldConf, "the pending configuration must be consumed only once")
					close(stopCh)
				}
				index := syncCalls - 1
				if index >= len(tt.configs) {
					index = len(tt.configs) - 1
				}
				desired := tt.configs[index]
				require.Equal(t, desired.Interval, ic.conf.Interval)
				require.Equal(t, desired.NormalThroughputNics, ic.conf.NormalThroughputNics)
				require.Equal(t, desired.NicAffinitySocketsPolicy, ic.conf.NicAffinitySocketsPolicy)
				if tuningCalls <= tt.failedAttempts {
					return false
				}
				successfulAttempts++
				lastReconciledConf = ic.conf
				return true
			}).Build()
			defer tuningMock.UnPatch()

			untilMock := mockey.Mock(wait.Until).IncludeCurrentGoRoutine().To(func(f func(), period time.Duration, localStopCh <-chan struct{}) {
				periods = append(periods, period)
				for i := 0; i < 8; i++ {
					select {
					case <-localStopCh:
						return
					default:
					}
					before := tuningCalls
					select {
					case <-stopCh:
					default:
						setDynamicConfig()
					}
					f()
					select {
					case <-localStopCh:
						require.Equal(t, before, tuningCalls, "reset or stop callbacks must not perform an extra tuning cycle")
						return
					default:
					}
				}
				t.Fatal("controller did not stop")
			}).Build()
			defer untilMock.UnPatch()

			ic.Run(stopCh)

			require.Equal(t, tt.failedAttempts+2, tuningCalls)
			require.Equal(t, 2, successfulAttempts)
			require.Equal(t, 5*time.Second, periods[0])
			require.Equal(t, time.Duration(tt.configs[len(tt.configs)-1].Interval)*time.Second, periods[len(periods)-1])
		})
	}
}
