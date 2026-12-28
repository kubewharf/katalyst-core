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

package advisor

import (
	"fmt"

	cliflag "k8s.io/component-base/cli/flag"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/advisor"
)

// CgroupMemoryLimitOptions holds startup default flags for the
// cgroup-memory-limit memory advisor plugin. Dynamic AQC configuration
// overrides these defaults at runtime when present.
type CgroupMemoryLimitOptions struct {
	Enable     bool
	ConfigFile string
}

// NewCgroupMemoryLimitOptions returns disabled default options.
func NewCgroupMemoryLimitOptions() *CgroupMemoryLimitOptions {
	return &CgroupMemoryLimitOptions{
		Enable: false,
	}
}

// AddFlags registers the cgroup-memory-limit startup flags.
func (o *CgroupMemoryLimitOptions) AddFlags(fss *cliflag.NamedFlagSets) {
	fs := fss.FlagSet("cgroup-memory-limit")

	fs.BoolVar(&o.Enable, "cgroup-memory-limit-enable", o.Enable,
		"default enable switch for the cgroup-memory-limit memory advisor plugin (overridden by config file enable or AQC)")
	fs.StringVar(&o.ConfigFile, "cgroup-memory-limit-config-file", o.ConfigFile,
		"absolute path to the JSON config file defining standalone cgroup v2 memory limit rules (memory.high is cgroup v2 only)")
}

// ApplyTo loads and validates the optional JSON config file into c.
// When the file explicitly sets "enable", that value takes precedence so the
// file is self-contained; otherwise the --cgroup-memory-limit-enable flag is used.
func (o *CgroupMemoryLimitOptions) ApplyTo(c *advisor.CgroupMemoryLimitConfiguration) error {
	if o.ConfigFile == "" {
		c.Enable = o.Enable
		c.Entries = nil
		return nil
	}

	raw, err := advisor.LoadCgroupMemoryLimitConfigFile(o.ConfigFile)
	if err != nil {
		return err
	}
	if raw.Enable == nil {
		enable := o.Enable
		raw.Enable = &enable
	}
	converted, err := advisor.ConvertCgroupMemoryLimitConfig(raw)
	if err != nil {
		return fmt.Errorf("invalid cgroup memory limit config file %q: %w", o.ConfigFile, err)
	}
	*c = *converted
	return nil
}
