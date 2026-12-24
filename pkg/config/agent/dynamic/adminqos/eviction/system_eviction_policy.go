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

package eviction

import (
	"fmt"
	"strings"
)

// System-level memory eviction evaluates two independent host-wide boolean
// policy expressions using `&&`, `||`, parentheses, and the `disabled` operand:
//
//   - SystemEvictionPolicy ("full"): may evict any eligible workload on the node.
//     It takes precedence over reclaimed eviction when both match.
//   - SystemReclaimedEvictionPolicy ("reclaimed"): restricts victims to
//     reclaimed workloads. Host-only Full signals such as host-memory-psi are
//     rejected here by ParseSystemReclaimedEvictionPolicy.
//
// Invalid expressions, unavailable configuration, or missing/stale samples fail
// closed (evaluate to false). Node MemoryPressure taint is asserted whenever
// reclaimed eviction triggers or an observed (non-evictionOnly, non-forecast)
// full signal matches; evictionOnly signals (host-memory-psi) and trend
// forecast hits evict without tainting the node.
const (
	// SystemEvictionTriggerWorkloadMemPSI reports cgroup v2 workload PSI pressure
	// across configured workload roots using a dual-domain pre-gate (root-local
	// workingSet/limit with local reclaim/events, or host MemAvailable with
	// kswapd/direct pgscan), lazy self-limited leaf exclusion, bounded-ratio
	// anti-dilution, and P50 stall verification. Sustained pressure asserts a
	// node-level MemoryPressure taint: reclaimed uses 1x MemPressureDuration and
	// full uses 3x MemPressureDuration.
	SystemEvictionTriggerWorkloadMemPSI = "workload-mem-psi"
	// SystemEvictionTriggerHostMemoryPSI is an opt-in, Full-only, evictionOnly
	// signal for sustained host memory stalls. It requires two consecutive
	// monotonic intervals within Window/MaxGap with MemFree and MemAvailable
	// below their configured thresholds, positive pgscan_direct deltas (when
	// RequireDirectReclaim is enabled), and full stall fraction >=
	// MinFullStallFraction. Does not assert MemoryPressure taint or use trends.
	SystemEvictionTriggerHostMemoryPSI = "host-memory-psi"
	// SystemEvictionTriggerSystemKswapdSteal requires the kswapd page-steal rate
	// detector to stay above SystemKswapdRateThreshold for at least
	// SystemKswapdRateExceedDurationThreshold seconds. Serves both full and
	// reclaimed eviction policies when the sample stream is fresh and monotonic.
	SystemEvictionTriggerSystemKswapdSteal = "system-kswapd-steal"
	// SystemEvictionTriggerSystemWatermark reports low system free memory
	// (adjusted by separate reclaimable factors for reclaimed and full policies)
	// against max(SystemFreeMemoryThresholdMinimum, MemTotal*watermark_scale/10000).
	// Supports optional trend forecasting on the full policy when
	// EnableSystemWatermarkTrend is enabled.
	SystemEvictionTriggerSystemWatermark = "system-watermark"
	// SystemEvictionTriggerKubeletAllocatableMemory reports pressure when a fresh
	// kubelet Pod-domain available memory sample falls below the effective hard
	// threshold. Defaults follow kubelet's Pod budget and memory.available hard
	// threshold; reserve and threshold overrides adjust the target budget and
	// threshold. Serves both full and reclaimed policies and supports optional
	// trend forecasting on the full policy when EnableSystemKubeletMemoryTrend
	// is enabled. Missing, invalid, or stale samples fail closed.
	SystemEvictionTriggerKubeletAllocatableMemory = "kubelet-allocatable-memory"
	// SystemEvictionPolicyDisabled is a reserved operand that is always false.
	SystemEvictionPolicyDisabled = "disabled"
	// DefaultSystemEvictionPolicy keeps the pre-existing workload PSI escalation.
	DefaultSystemEvictionPolicy = SystemEvictionTriggerWorkloadMemPSI
	// DefaultSystemReclaimedEvictionPolicy preserves PSI or watermark eviction.
	DefaultSystemReclaimedEvictionPolicy = SystemEvictionTriggerWorkloadMemPSI + " || " + SystemEvictionTriggerSystemWatermark
)

const (
	systemEvictionPolicyMaxLength = 512
	systemEvictionPolicyMaxDepth  = 16
	systemEvictionPolicyMaxSource = 8
)

// SystemEvictionPolicyExpr is a parsed, reusable expression. It is immutable
// after construction, so callers may share it across goroutines.
type SystemEvictionPolicyExpr struct {
	root *systemPolicyNode
}

type systemPolicyOp uint8

const (
	systemPolicyAtom systemPolicyOp = iota
	systemPolicyAnd
	systemPolicyOr
	systemPolicyDisabled
)

type systemPolicyNode struct {
	op          systemPolicyOp
	source      string
	left, right *systemPolicyNode
}

// ParseSystemEvictionPolicy validates and compiles the expression. Static
// options reject invalid input; dynamic consumers fail closed on invalid input.
func ParseSystemEvictionPolicy(expr string) (*SystemEvictionPolicyExpr, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("system eviction policy is empty")
	}
	if len(expr) > systemEvictionPolicyMaxLength {
		return nil, fmt.Errorf("system eviction policy exceeds %d bytes", systemEvictionPolicyMaxLength)
	}
	p := &systemPolicyParser{src: expr}
	root, err := p.parseOr(0)
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.src) {
		return nil, fmt.Errorf("unexpected %q at offset %d", p.src[p.pos:], p.pos)
	}
	return &SystemEvictionPolicyExpr{root: root}, nil
}

// ParseSystemReclaimedEvictionPolicy excludes signals that are only valid in the full policy.
func ParseSystemReclaimedEvictionPolicy(expr string) (*SystemEvictionPolicyExpr, error) {
	policy, err := ParseSystemEvictionPolicy(expr)
	if err != nil {
		return nil, err
	}
	for _, source := range policy.Sources() {
		if source == SystemEvictionTriggerHostMemoryPSI {
			return nil, fmt.Errorf("system eviction trigger %q is only supported in the full policy", source)
		}
	}
	return policy, nil
}

// Sources returns the detectors referenced by the expression, de-duplicated and
// in first-appearance order. Only these detectors need to be executed.
func (e *SystemEvictionPolicyExpr) Sources() []string {
	if e == nil || e.root == nil {
		return nil
	}
	seen := make(map[string]bool, systemEvictionPolicyMaxSource)
	out := make([]string, 0, systemEvictionPolicyMaxSource)
	var walk func(*systemPolicyNode)
	walk = func(n *systemPolicyNode) {
		if n == nil {
			return
		}
		if n.op == systemPolicyAtom && !seen[n.source] {
			seen[n.source] = true
			out = append(out, n.source)
		}
		walk(n.left)
		walk(n.right)
	}
	walk(e.root)
	return out
}

// TopLevelBranches splits only the outer OR chain. Nested expressions under
// AND remain intact; no distributive expansion or additional sources are added.
// Returned expressions share immutable nodes but own their slice and wrappers.
func (e *SystemEvictionPolicyExpr) TopLevelBranches() []*SystemEvictionPolicyExpr {
	if e == nil || e.root == nil {
		return nil
	}
	var branches []*SystemEvictionPolicyExpr
	var walk func(*systemPolicyNode)
	walk = func(n *systemPolicyNode) {
		if n.op == systemPolicyOr {
			walk(n.left)
			walk(n.right)
			return
		}
		branches = append(branches, &SystemEvictionPolicyExpr{root: n})
	}
	walk(e.root)
	return branches
}

// String renders a whitespace-free expression with only necessary parentheses.
func (e *SystemEvictionPolicyExpr) String() string {
	if e == nil || e.root == nil {
		return ""
	}
	var out strings.Builder
	var write func(*systemPolicyNode, bool)
	write = func(n *systemPolicyNode, inAnd bool) {
		parentheses := inAnd && n.op == systemPolicyOr
		if parentheses {
			out.WriteByte('(')
		}
		switch n.op {
		case systemPolicyAtom:
			out.WriteString(n.source)
		case systemPolicyDisabled:
			out.WriteString(SystemEvictionPolicyDisabled)
		case systemPolicyAnd, systemPolicyOr:
			write(n.left, n.op == systemPolicyAnd)
			if n.op == systemPolicyAnd {
				out.WriteString("&&")
			} else {
				out.WriteString("||")
			}
			write(n.right, n.op == systemPolicyAnd)
		}
		if parentheses {
			out.WriteByte(')')
		}
	}
	write(e.root, false)
	return out.String()
}

// Matches evaluates the expression. Sources without reliable samples or signals
// evaluate to false; reliable PSI roots remain usable when another root fails.
// The caller supplies each source's reliable signal through hit.
func (e *SystemEvictionPolicyExpr) Matches(hit func(source string) bool) bool {
	if e == nil || e.root == nil || hit == nil {
		return false
	}
	return e.root.eval(hit)
}

func (n *systemPolicyNode) eval(hit func(string) bool) bool {
	switch n.op {
	case systemPolicyAtom:
		return hit(n.source)
	case systemPolicyDisabled:
		return false
	case systemPolicyAnd:
		// Short-circuit keeps a failing source from running the second branch.
		return n.left.eval(hit) && n.right.eval(hit)
	case systemPolicyOr:
		return n.left.eval(hit) || n.right.eval(hit)
	}
	return false
}

type systemPolicyParser struct {
	src string
	pos int
}

func (p *systemPolicyParser) skipSpace() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *systemPolicyParser) parseOr(depth int) (*systemPolicyNode, error) {
	left, err := p.parseAnd(depth)
	if err != nil {
		return nil, err
	}
	for {
		p.skipSpace()
		if !strings.HasPrefix(p.src[p.pos:], "||") {
			return left, nil
		}
		p.pos += 2
		right, err := p.parseAnd(depth)
		if err != nil {
			return nil, err
		}
		left = &systemPolicyNode{op: systemPolicyOr, left: left, right: right}
	}
}

func (p *systemPolicyParser) parseAnd(depth int) (*systemPolicyNode, error) {
	left, err := p.parseTerm(depth)
	if err != nil {
		return nil, err
	}
	for {
		p.skipSpace()
		if !strings.HasPrefix(p.src[p.pos:], "&&") {
			return left, nil
		}
		p.pos += 2
		right, err := p.parseTerm(depth)
		if err != nil {
			return nil, err
		}
		left = &systemPolicyNode{op: systemPolicyAnd, left: left, right: right}
	}
}

func (p *systemPolicyParser) parseTerm(depth int) (*systemPolicyNode, error) {
	if depth > systemEvictionPolicyMaxDepth {
		return nil, fmt.Errorf("system eviction policy nests deeper than %d", systemEvictionPolicyMaxDepth)
	}
	p.skipSpace()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("system eviction policy ends with a missing operand")
	}
	if p.src[p.pos] == '(' {
		p.pos++
		node, err := p.parseOr(depth + 1)
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return nil, fmt.Errorf("system eviction policy misses a closing parenthesis")
		}
		p.pos++
		return node, nil
	}
	if p.src[p.pos] == ')' {
		return nil, fmt.Errorf("system eviction policy has an unexpected ')' at offset %d", p.pos)
	}
	ident := p.scanIdent()
	switch ident {
	case SystemEvictionTriggerWorkloadMemPSI, SystemEvictionTriggerSystemKswapdSteal, SystemEvictionTriggerSystemWatermark, SystemEvictionTriggerKubeletAllocatableMemory, SystemEvictionTriggerHostMemoryPSI:
		return &systemPolicyNode{op: systemPolicyAtom, source: ident}, nil
	case SystemEvictionPolicyDisabled:
		return &systemPolicyNode{op: systemPolicyDisabled}, nil
	case "":
		return nil, fmt.Errorf("system eviction policy has an invalid operand at offset %d", p.pos)
	default:
		return nil, fmt.Errorf("unsupported system eviction trigger %q", ident)
	}
}

func (p *systemPolicyParser) scanIdent() string {
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' {
			p.pos++
			continue
		}
		break
	}
	return p.src[start:p.pos]
}
