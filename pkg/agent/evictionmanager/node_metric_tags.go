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

package evictionmanager

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	clocks "k8s.io/utils/clock"

	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/eviction"
	metanode "github.com/kubewharf/katalyst-core/pkg/metaserver/agent/node"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

// nodeMetricTags owns an in-memory snapshot for one agent node. Network I/O is
// confined to Run; snapshot is called once by each eviction collection batch.
// Missing labels use unknown. Failed reads retain the last successful snapshot
// only until maxAge; the source timestamp, not a cache hit, defines freshness.
type nodeMetricTags struct {
	fetcher                 metanode.NodeFetcher
	nodeName                string
	mapping                 map[string]string
	keys                    []string
	period, maxAge, timeout time.Duration
	clock                   clocks.WithTicker

	mu         sync.RWMutex
	tags       []metrics.MetricTag
	observedAt time.Time
}

func newNodeMetricTags(conf *evictionconfig.GenericEvictionConfiguration, fetcher metanode.NodeFetcher, nodeName string) (*nodeMetricTags, error) {
	if len(conf.NodeMetricLabels) == 0 {
		return nil, nil
	}
	if fetcher == nil || nodeName == "" || conf.NodeMetricRefreshPeriod <= 0 || conf.NodeMetricFetchTimeout <= 0 || conf.NodeMetricMaxAge < conf.NodeMetricRefreshPeriod {
		return nil, fmt.Errorf("invalid node metric metadata configuration or fetcher")
	}
	p := &nodeMetricTags{fetcher: fetcher, nodeName: nodeName, mapping: make(map[string]string, len(conf.NodeMetricLabels)), period: conf.NodeMetricRefreshPeriod, maxAge: conf.NodeMetricMaxAge, timeout: conf.NodeMetricFetchTimeout, clock: clocks.RealClock{}}
	for label, tag := range conf.NodeMetricLabels {
		p.mapping[label] = tag
		p.keys = append(p.keys, label)
	}
	sort.Strings(p.keys)
	return p, nil
}

func (p *nodeMetricTags) Run(ctx context.Context) {
	if p == nil {
		return
	}
	ticker := p.clock.NewTicker(p.period)
	defer ticker.Stop()
	p.refresh(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			p.refresh(ctx)
		}
	}
}

func (p *nodeMetricTags) refresh(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	source, ok := p.fetcher.(metanode.SnapshotFetcher)
	if !ok {
		// Never treat an opaque cache hit as a successful source refresh.
		general.Warningf("node metric fetcher does not expose source observation timestamps")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	n, observedAt, err := source.GetNodeSnapshot(ctx)
	if err != nil {
		general.Warningf("refresh node metric labels failed: %v", err)
		return
	}
	now := p.clock.Now()
	if ctx.Err() != nil || n == nil || n.Name != p.nodeName || observedAt.IsZero() || observedAt.After(now) {
		general.Warningf("ignoring invalid node metric snapshot for %s", p.nodeName)
		return
	}
	tags := make([]metrics.MetricTag, 0, len(p.keys))
	for _, label := range p.keys {
		value := n.Labels[label]
		if value == "" {
			value = UserUnknown
		}
		tags = append(tags, metrics.MetricTag{Key: p.mapping[label], Val: value})
	}
	p.mu.Lock()
	// A stale source response must not replace a newer successful observation.
	if !observedAt.Before(p.observedAt) {
		p.tags = tags
		p.observedAt = observedAt
	}
	p.mu.Unlock()
}

func (p *nodeMetricTags) snapshot() []metrics.MetricTag {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := p.clock.Now()
	if !p.observedAt.IsZero() && !now.Before(p.observedAt) && now.Sub(p.observedAt) < p.maxAge {
		return append([]metrics.MetricTag(nil), p.tags...)
	}
	tags := make([]metrics.MetricTag, 0, len(p.keys))
	for _, label := range p.keys {
		tags = append(tags, metrics.MetricTag{Key: p.mapping[label], Val: UserUnknown})
	}
	return tags
}
