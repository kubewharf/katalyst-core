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

package options

import (
	"github.com/spf13/pflag"

	"github.com/kubewharf/katalyst-core/pkg/config/generic"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

type LogsOptions struct {
	LogPackageLevel    general.LoggingPKG
	LogFileMaxSizeInMB uint64
	CustomLogDir       string
	LogBufferSize      int
	LogFileMaxAge      int
	LogFileMaxBackups  int

	stderrThreshold *pflag.Flag
}

func NewLogsOptions() *LogsOptions {
	return &LogsOptions{
		LogPackageLevel:    general.LoggingPKGFull,
		LogFileMaxSizeInMB: 1800,
	}
}

// AddFlags adds flags  to the specified FlagSet.
func (o *LogsOptions) AddFlags(fs *pflag.FlagSet) {
	o.stderrThreshold = fs.Lookup("stderrthreshold")
	fs.StringVar(&o.CustomLogDir, "custom_log_dir", o.CustomLogDir, "directory to store logs for custom logger")
	fs.Var(&o.LogPackageLevel, "logs-package-level", "the default package level for logging")
	fs.Uint64Var(&o.LogFileMaxSizeInMB, "log-file-max-size", o.LogFileMaxSizeInMB, "Max size of klog file in MB.")
	fs.IntVar(&o.LogBufferSize, "log-buffer-size", o.LogBufferSize, "size of the ring buffer to store async logs")
	fs.IntVar(&o.LogFileMaxAge, "log-file-max-age", o.LogFileMaxAge, "max age of klog log file in days")
	fs.IntVar(&o.LogFileMaxBackups, "log-file-max-backups", o.LogFileMaxBackups, "max number of klog log file backups")
}

func (o *LogsOptions) ApplyTo(c *generic.LogConfiguration) error {
	// Normalize only the omitted native default before any logger or component
	// starts. Explicit stderr routing remains subject to the logger's validation.
	if o.CustomLogDir != "" && o.LogBufferSize > 0 && o.stderrThreshold != nil && !o.stderrThreshold.Changed {
		if err := o.stderrThreshold.Value.Set("FATAL"); err != nil {
			return err
		}
	}
	general.SetDefaultLoggingPackage(o.LogPackageLevel)
	general.SetLogFileMaxSize(o.LogFileMaxSizeInMB)
	c.CustomLogDir = o.CustomLogDir
	c.LogBufferSize = o.LogBufferSize
	c.LogFileMaxSize = int(o.LogFileMaxSizeInMB)
	c.LogFileMaxAge = o.LogFileMaxAge
	c.LogFileMaxBackups = o.LogFileMaxBackups
	return nil
}
