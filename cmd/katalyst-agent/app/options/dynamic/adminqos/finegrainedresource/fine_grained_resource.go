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
	cliflag "k8s.io/component-base/cli/flag"

	finegrainedresourceconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/finegrainedresource"
)

type FineGrainedResourceOptions struct {
	*CNIOptions
}

func NewFineGrainedResourceOptions() *FineGrainedResourceOptions {
	return &FineGrainedResourceOptions{CNIOptions: NewCNIOptions()}
}

func (o *FineGrainedResourceOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	o.CNIOptions.AddFlags(fss)
}

func (o *FineGrainedResourceOptions) ApplyTo(c *finegrainedresourceconfig.FineGrainedResourceConfiguration) error {
	return o.CNIOptions.ApplyTo(c.CNIConfiguration)
}
