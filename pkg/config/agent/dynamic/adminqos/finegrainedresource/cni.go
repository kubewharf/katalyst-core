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

package finegrainedresource

import (
	"k8s.io/klog/v2"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/crd"
)

type CNIConfiguration struct {
	// ReservedUnderlayIPs is the number of underlay IPv6 addresses reserved as a buffer to accommodate additional pods
	// in case of pod oversubscription.
	// These addresses are excluded from the reported underlay IPv6 capacity.
	ReservedUnderlayIPs int64
}

func NewCNIConfiguration() *CNIConfiguration {
	return &CNIConfiguration{}
}

func (c *CNIConfiguration) ApplyConfiguration(conf *crd.DynamicConfigCRD) {
	if aqc := conf.AdminQoSConfiguration; aqc != nil &&
		aqc.Spec.Config.FineGrainedResourceConfig != nil &&
		aqc.Spec.Config.FineGrainedResourceConfig.CNIConfig != nil {
		reserved := aqc.Spec.Config.FineGrainedResourceConfig.CNIConfig.ReservedUnderlayIPs
		if reserved == nil {
			return
		}
		if *reserved < 0 {
			klog.Warningf("ignoring negative CNI reservedUnderlayIPs: %d", *reserved)
			return
		}
		c.ReservedUnderlayIPs = *reserved
	}
}
