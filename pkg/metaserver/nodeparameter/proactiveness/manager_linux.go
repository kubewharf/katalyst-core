//go:build linux
// +build linux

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

package proactiveness

import procfs "github.com/kubewharf/katalyst-core/pkg/util/procfs/manager"

func hostIO() (func() (int32, error), func(int32) error) {
	path := procfs.VMCompactionProactivenessPath
	return func() (int32, error) { return procfs.ReadVMCompactionProactivenessAtPath(path) }, func(v int32) error { return procfs.WriteVMCompactionProactivenessAtPath(path, v) }
}
