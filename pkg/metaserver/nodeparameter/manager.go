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

// Package nodeparameter owns node-wide parameter capabilities and their lifecycle.
package nodeparameter

import (
	"context"

	"github.com/kubewharf/katalyst-core/pkg/metaserver/nodeparameter/proactiveness"
)

// Manager groups node parameter capabilities and their shared lifecycle.
type Manager interface {
	Proactiveness() proactiveness.Service
	Run(ctx context.Context)
}

type manager struct {
	proactiveness *proactiveness.Manager
}

var _ Manager = (*manager)(nil)

// NewManager constructs parameter capabilities without reading config or host I/O.
func NewManager() Manager {
	return &manager{proactiveness: proactiveness.NewManager()}
}

func (m *manager) Proactiveness() proactiveness.Service { return m.proactiveness }

func (m *manager) Run(ctx context.Context) {
	// Each capability owns its timer and parameter lock. With one capability there
	// is no need for a registry or a second scheduler.
	m.proactiveness.Run(ctx)
}
