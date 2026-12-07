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
	"fmt"

	cliflag "k8s.io/component-base/cli/flag"

	finegrainedresourceconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/finegrainedresource"
)

type CNIOptions struct {
	ReservedUnderlayIPs int64
}

func NewCNIOptions() *CNIOptions {
	return &CNIOptions{ReservedUnderlayIPs: 10}
}

func (o *CNIOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	fs := fss.FlagSet("network_resource_plugin")
	fs.Int64Var(&o.ReservedUnderlayIPs, "reserved-underlay-ips",
		o.ReservedUnderlayIPs, "underlay IPv6 addresses reserved from reporting; overridden by KCC when set")
}

func (o *CNIOptions) ApplyTo(c *finegrainedresourceconfig.CNIConfiguration) error {
	if o.ReservedUnderlayIPs < 0 {
		return fmt.Errorf("reserved-underlay-ips must not be negative: %d", o.ReservedUnderlayIPs)
	}
	c.ReservedUnderlayIPs = o.ReservedUnderlayIPs
	return nil
}
