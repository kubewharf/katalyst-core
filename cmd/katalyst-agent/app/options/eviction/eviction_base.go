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

package eviction

import (
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	cliflag "k8s.io/component-base/cli/flag"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	"github.com/kubewharf/katalyst-core/pkg/consts"
)

// maxNodeMetricTagLength bounds configured node metric tag names.
const maxNodeMetricTagLength = 255

// GenericEvictionOptions holds the configurations for eviction manager.
type GenericEvictionOptions struct {
	InnerPlugins []string

	// ConditionTransitionPeriod is duration the eviction manager has to wait before transitioning out of a condition.
	ConditionTransitionPeriod time.Duration

	// EvictionManagerSyncPeriod is the interval duration that eviction manager fetches information from registered plugins
	EvictionManagerSyncPeriod time.Duration

	// those two variables are used to filter out eviction-free pods
	EvictionSkippedAnnotationKeys []string
	EvictionSkippedLabelKeys      []string

	// EvictionBurst limit the burst eviction counts
	EvictionBurst int

	// PodKiller specify the pod killer implementation
	PodKiller string

	// QoSPodKillers specify the pod killer implementation for different QoS levels
	QoSPodKillers map[string]string

	// StrictAuthentication means whether to authenticate plugins strictly
	StrictAuthentication bool

	// PodMetricLabels defines the pod labels to be added into metric selector list.
	PodMetricLabels []string

	// PodMetricAnnotations defines the pod annotations to be added into metric selector list.
	PodMetricAnnotations []string

	NodeMetricLabels        map[string]string
	NodeMetricRefreshPeriod time.Duration
	NodeMetricMaxAge        time.Duration
	NodeMetricFetchTimeout  time.Duration

	// RecordManager specifies the eviction record manager to use
	RecordManager string

	// HostPathNotifierPathRoot is the root path for host-path notifier
	HostPathNotifierRootPath string

	// EvictionExplicitTriggerAnnotationKey/Value configure the marker
	// annotation that katalyst-agent stamps onto Eviction API objects it
	// creates. This signals to higher-level components that the eviction is
	// triggered by katalyst-agent and provides information for them to listen
	// to and react on.
	EvictionExplicitTriggerAnnotationKey   string
	EvictionExplicitTriggerAnnotationValue string
}

// NewGenericEvictionOptions creates a new Options with a default config.
func NewGenericEvictionOptions() *GenericEvictionOptions {
	return &GenericEvictionOptions{
		InnerPlugins:                  []string{},
		ConditionTransitionPeriod:     5 * time.Minute,
		EvictionManagerSyncPeriod:     5 * time.Second,
		EvictionSkippedAnnotationKeys: []string{},
		EvictionSkippedLabelKeys:      []string{},
		EvictionBurst:                 3,
		HostPathNotifierRootPath:      "/opt/katalyst",
		PodKiller:                     consts.KillerNameEvictionKiller,
		StrictAuthentication:          false,
		NodeMetricLabels:              map[string]string{},
		NodeMetricRefreshPeriod:       5 * time.Second,
		NodeMetricMaxAge:              30 * time.Second,
		NodeMetricFetchTimeout:        3 * time.Second,
	}
}

// AddFlags adds flags  to the specified FlagSet.
func (o *GenericEvictionOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	fs := fss.FlagSet("eviction")

	fs.StringSliceVar(&o.InnerPlugins, "eviction-plugins", o.InnerPlugins, fmt.Sprintf(""+
		"A list of eviction plugins to enable. '*' enables all on-by-default eviction plugins, 'foo' enables the eviction plugin "+
		"named 'foo', '-foo' disables the eviction plugin named 'foo'"))

	fs.DurationVar(&o.ConditionTransitionPeriod, "eviction-condition-transition-period", o.ConditionTransitionPeriod,
		"duration the eviction manager has to wait before transitioning out of a condition")

	fs.DurationVar(&o.EvictionManagerSyncPeriod, "eviction-manager-sync-period", o.EvictionManagerSyncPeriod,
		"interval duration that eviction manager fetches information from registered plugins")

	fs.StringSliceVar(&o.EvictionSkippedAnnotationKeys, "eviction-skipped-annotation", o.EvictionSkippedAnnotationKeys,
		"A list of annotations to identify a bunch of pods that should be filtered out during eviction")
	fs.StringSliceVar(&o.EvictionSkippedLabelKeys, "eviction-skipped-labels", o.EvictionSkippedLabelKeys,
		"A list of labels to identify a bunch of pods that should be filtered out during eviction")

	fs.IntVar(&o.EvictionBurst, "eviction-burst", o.EvictionBurst,
		"The burst amount of pods to be evicted by edition manager")

	fs.StringVar(&o.PodKiller, "pod-killer", o.PodKiller,
		"the pod killer used to evict pod")

	fs.StringToStringVar(&o.QoSPodKillers, "qos-pod-killers", o.QoSPodKillers,
		"the pod killer used to evict pod for different QoS levels")

	fs.BoolVar(&o.StrictAuthentication, "strict-authentication", o.StrictAuthentication,
		"whether to authenticate plugins strictly, the out-of-tree plugins must use valid and authorized token "+
			"to register if it set to true")

	fs.StringSliceVar(&o.PodMetricLabels, "eviction-pod-metric-labels", o.PodMetricLabels,
		"The pod labels to be added into metric selector list")
	fs.StringSliceVar(&o.PodMetricAnnotations, "eviction-pod-metric-annotations", o.PodMetricAnnotations,
		"The pod annotations to be added into metric selector list")
	fs.StringToStringVar(&o.NodeMetricLabels, "eviction-node-metric-labels", o.NodeMetricLabels,
		"Node label to metric tag mapping for victims metrics, e.g. scenario=node_scenario; empty disables refresh")
	fs.DurationVar(&o.NodeMetricRefreshPeriod, "eviction-node-metric-refresh-period", o.NodeMetricRefreshPeriod,
		"Background node metadata refresh period; victims reporting never performs network I/O")
	fs.DurationVar(&o.NodeMetricMaxAge, "eviction-node-metric-max-age", o.NodeMetricMaxAge,
		"Maximum age of a successful node observation; older values are reported as unknown")
	fs.DurationVar(&o.NodeMetricFetchTimeout, "eviction-node-metric-fetch-timeout", o.NodeMetricFetchTimeout,
		"Timeout for each background node metadata fetch")

	fs.StringVar(&o.RecordManager, "eviction-record-manager", o.RecordManager,
		"the eviction record manager to use")

	fs.StringVar(&o.HostPathNotifierRootPath, "pod-notifier-root-path", o.HostPathNotifierRootPath,
		"root path of host-path notifier")

	fs.StringVar(&o.EvictionExplicitTriggerAnnotationKey, "eviction-explicit-trigger-annotation-key",
		o.EvictionExplicitTriggerAnnotationKey,
		"Marker annotation key stamped onto the Eviction API object created by katalyst-agent. "+
			"This indicates the eviction is triggered by katalyst-agent, so higher-level "+
			"components can listen to this information and react accordingly. "+
			"Requires non-empty value too.")
	fs.StringVar(&o.EvictionExplicitTriggerAnnotationValue, "eviction-explicit-trigger-annotation-value",
		o.EvictionExplicitTriggerAnnotationValue,
		"Marker annotation value stamped onto the Eviction API object created by katalyst-agent. "+
			"Requires non-empty key too.")
}

// ApplyTo fills up config with options
func (o *GenericEvictionOptions) ApplyTo(c *evictionconfig.GenericEvictionConfiguration) error {
	if err := o.applyNodeMetricOptions(c); err != nil {
		return err
	}
	c.InnerPlugins = o.InnerPlugins
	c.ConditionTransitionPeriod = o.ConditionTransitionPeriod
	c.EvictionManagerSyncPeriod = o.EvictionManagerSyncPeriod
	c.EvictionSkippedAnnotationKeys.Insert(o.EvictionSkippedAnnotationKeys...)
	c.EvictionSkippedLabelKeys.Insert(o.EvictionSkippedLabelKeys...)
	c.EvictionBurst = o.EvictionBurst
	c.PodKiller = o.PodKiller
	c.QoSPodKillers = o.QoSPodKillers
	c.StrictAuthentication = o.StrictAuthentication
	c.PodMetricLabels.Insert(o.PodMetricLabels...)
	c.PodMetricAnnotations.Insert(o.PodMetricAnnotations...)
	c.RecordManager = o.RecordManager
	c.HostPathNotifierRootPath = o.HostPathNotifierRootPath
	c.EvictionExplicitTriggerAnnotationKey = o.EvictionExplicitTriggerAnnotationKey
	c.EvictionExplicitTriggerAnnotationValue = o.EvictionExplicitTriggerAnnotationValue

	return nil
}

func (o *GenericEvictionOptions) applyNodeMetricOptions(c *evictionconfig.GenericEvictionConfiguration) error {
	labels := make(map[string]string, len(o.NodeMetricLabels))
	if len(o.NodeMetricLabels) > 0 {
		if o.NodeMetricRefreshPeriod <= 0 {
			return fmt.Errorf("--eviction-node-metric-refresh-period must be positive, got %s", o.NodeMetricRefreshPeriod)
		}
		if o.NodeMetricFetchTimeout <= 0 {
			return fmt.Errorf("--eviction-node-metric-fetch-timeout must be positive, got %s", o.NodeMetricFetchTimeout)
		}
		if o.NodeMetricMaxAge < o.NodeMetricRefreshPeriod {
			return fmt.Errorf("--eviction-node-metric-max-age (%s) must be at least --eviction-node-metric-refresh-period (%s)",
				o.NodeMetricMaxAge, o.NodeMetricRefreshPeriod)
		}
		seen := make(map[string]struct{}, len(o.NodeMetricLabels))
		for label, tag := range o.NodeMetricLabels {
			if problems := validation.IsQualifiedName(label); len(problems) > 0 {
				return fmt.Errorf("invalid node metric label %q: %s", label, strings.Join(problems, "; "))
			}
			if len(tag) > maxNodeMetricTagLength {
				return fmt.Errorf("node metric tag %q exceeds the maximum length of %d bytes", tag, maxNodeMetricTagLength)
			}
			if strings.TrimSpace(tag) == "" {
				return fmt.Errorf("node metric tag for label %q must not be empty", label)
			}
			if _, exists := seen[tag]; exists {
				return fmt.Errorf("duplicate node metric tag %q", tag)
			}
			seen[tag] = struct{}{}
			labels[label] = tag
		}
	}
	c.NodeMetricLabels = labels
	c.NodeMetricRefreshPeriod = o.NodeMetricRefreshPeriod
	c.NodeMetricMaxAge = o.NodeMetricMaxAge
	c.NodeMetricFetchTimeout = o.NodeMetricFetchTimeout
	return nil
}

func (o *GenericEvictionOptions) Config() (*evictionconfig.GenericEvictionConfiguration, error) {
	c := evictionconfig.NewGenericEvictionConfiguration()
	if err := o.ApplyTo(c); err != nil {
		return nil, err
	}
	return c, nil
}

type EvictionOptions struct {
	*ReclaimedResourcesEvictionOptions
	*MemoryPressureEvictionOptions
	*CPUPressureEvictionOptions
}

func NewEvictionOptions() *EvictionOptions {
	return &EvictionOptions{
		ReclaimedResourcesEvictionOptions: NewReclaimedResourcesEvictionOptions(),
		MemoryPressureEvictionOptions:     NewMemoryPressureEvictionOptions(),
		CPUPressureEvictionOptions:        NewCPUPressureEvictionOptions(),
	}
}

func (o *EvictionOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	o.ReclaimedResourcesEvictionOptions.AddFlags(fss)
	o.MemoryPressureEvictionOptions.AddFlags(fss)
	o.CPUPressureEvictionOptions.AddFlags(fss)
}

// ApplyTo fills up config with options
func (o *EvictionOptions) ApplyTo(c *evictionconfig.EvictionConfiguration) error {
	var errList []error
	errList = append(errList,
		o.ReclaimedResourcesEvictionOptions.ApplyTo(c.ReclaimedResourcesEvictionConfiguration),
		o.MemoryPressureEvictionOptions.ApplyTo(c.MemoryPressureEvictionConfiguration),
		o.CPUPressureEvictionOptions.ApplyTo(c.CPUPressureEvictionConfiguration),
	)
	return errors.NewAggregate(errList)
}

func (o *EvictionOptions) Config() (*evictionconfig.EvictionConfiguration, error) {
	c := evictionconfig.NewEvictionConfiguration()
	if err := o.ApplyTo(c); err != nil {
		return nil, err
	}
	return c, nil
}
