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

package memory

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic"
	evictionconfig "github.com/kubewharf/katalyst-core/pkg/config/agent/dynamic/adminqos/eviction"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

// systemPressureResult reports pressure signals for each eviction scope.
// Policies independently consume these signals; a later PSI stage must not
// erase the earlier reclaimed-pressure signal.
type systemPressureResult struct {
	fullEviction      bool
	reclaimedEviction bool
}

type systemPressurePolicy struct {
	source   string
	expr     *evictionconfig.SystemEvictionPolicyExpr
	err      error
	branches []systemPressurePolicyBranch
}

type systemPressurePolicyBranch struct {
	expr *evictionconfig.SystemEvictionPolicyExpr
	tag  string
}

const systemPressureBranchTagMaxLength = 255

var systemPressureBranchTagReplacer = strings.NewReplacer("&&", "_and_", "||", "_or_", "(", "_lp_", ")", "_rp_")

func effectiveSystemPressurePolicy(policy *string, fallback string) string {
	if policy == nil {
		return fallback
	}
	return *policy
}

func (p *systemPressurePolicy) refresh(name string, policy *string, fallback string,
	parse func(string) (*evictionconfig.SystemEvictionPolicyExpr, error),
) {
	source := effectiveSystemPressurePolicy(policy, fallback)
	if (p.expr != nil || p.err != nil) && p.source == source {
		return
	}
	p.source = source
	p.expr, p.err = parse(source)
	p.branches = nil
	if p.err != nil {
		general.Errorf("invalid %s policy %q: %v", name, source, p.err)
		return
	}
	seen := make(map[string]bool)
	for _, branch := range p.expr.TopLevelBranches() {
		text := branch.String()
		if seen[text] {
			continue
		}
		seen[text] = true
		tag := systemPressureBranchTagReplacer.Replace(text)
		if len(tag) > systemPressureBranchTagMaxLength {
			tag = fmt.Sprintf("expr_%x", sha256.Sum256([]byte(text)))
			general.Infof("system pressure policy branch tag=%s expression=%s", tag, text)
		}
		p.branches = append(p.branches, systemPressurePolicyBranch{expr: branch, tag: tag})
	}
}

func (s *SystemPressureEvictionPlugin) detectorFor(source string) *systemPressureDetector {
	for i := range s.detectors {
		if s.detectors[i].source == source {
			return &s.detectors[i]
		}
	}
	return nil
}

func (s *SystemPressureEvictionPlugin) observedFullMet() bool {
	return s.evictionPolicy.expr.Matches(func(source string) bool {
		d := s.detectorFor(source)
		return d != nil && !d.evictionOnly && d.result.fullEviction
	})
}

func (s *SystemPressureEvictionPlugin) fullSignalMet(source string) bool {
	d := s.detectorFor(source)
	return d != nil && (d.result.fullEviction || d.forecast.hit)
}

func (s *SystemPressureEvictionPlugin) reclaimedSignalMet(source string) bool {
	d := s.detectorFor(source)
	return d != nil && d.result.reclaimedEviction
}

func (s *SystemPressureEvictionPlugin) evaluateSystemPressurePolicies() {
	s.evictionTriggered = s.evictionPolicy.expr.Matches(s.fullSignalMet)
	s.reclaimedEvictionTriggered = s.reclaimedPolicy.expr.Matches(s.reclaimedSignalMet)
}

func (p *systemPressurePolicy) matchingBranchTags(match func(string) bool) []string {
	var tags []string
	for _, branch := range p.branches {
		if branch.expr.Matches(match) {
			tags = append(tags, branch.tag)
		}
	}
	return tags
}

// Emit only from a completed detection round. Decision revalidation may revoke
// pressure but must not count the same samples again or rerun any detector.
func (s *SystemPressureEvictionPlugin) emitSystemPressurePolicyBranches() {
	for _, policy := range []struct {
		signal string
		value  *systemPressurePolicy
		match  func(string) bool
	}{
		{metricsTagValueSignalFullEviction, &s.evictionPolicy, s.fullSignalMet},
		{metricsTagValueSignalReclaimedEviction, &s.reclaimedPolicy, s.reclaimedSignalMet},
	} {
		for _, tag := range policy.value.matchingBranchTags(policy.match) {
			_ = s.emitter.StoreInt64(metricsNameSystemPressurePolicyBranch, 1, metrics.MetricTypeNameCount,
				metrics.MetricTag{Key: metricsTagKeySignal, Val: policy.signal},
				metrics.MetricTag{Key: metricsTagKeyBranch, Val: tag})
		}
	}
}

func systemPressureSources(full, reclaimed *evictionconfig.SystemEvictionPolicyExpr) sets.String {
	return sets.NewString(full.Sources()...).Insert(reclaimed.Sources()...)
}

// Hooks receive prepare-phase snapshots, so derive sampling enablement from
// both policies rather than the plugin cache, including rapid A -> B -> A.
func systemDetectionSources(conf *dynamic.Configuration) sets.String {
	if conf == nil || !conf.EnableSystemLevelEviction {
		return sets.NewString()
	}
	full, _ := evictionconfig.ParseSystemEvictionPolicy(
		effectiveSystemPressurePolicy(conf.SystemEvictionPolicy, evictionconfig.DefaultSystemEvictionPolicy))
	reclaimed, _ := evictionconfig.ParseSystemReclaimedEvictionPolicy(
		effectiveSystemPressurePolicy(conf.SystemReclaimedEvictionPolicy, evictionconfig.DefaultSystemReclaimedEvictionPolicy))
	return systemPressureSources(full, reclaimed)
}
