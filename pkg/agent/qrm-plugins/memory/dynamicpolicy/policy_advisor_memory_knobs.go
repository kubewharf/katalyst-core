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

package dynamicpolicy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/memory/dynamicpolicy/memoryadvisor"
	"github.com/kubewharf/katalyst-core/pkg/agent/qrm-plugins/util"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	"github.com/kubewharf/katalyst-core/pkg/util/asyncworker"
	cgroupcommon "github.com/kubewharf/katalyst-core/pkg/util/cgroup/common"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

const memoryPluginAsyncWorkTopicMemoryKnobs = "qrm_memory_plugin_memory_knobs"

var errAdvisorMemoryCgroupIdentityChanged = cgroupcommon.ErrCgroupIdentityChanged

func advisorMemoryKnobCancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Snapshots are immutable; high and max must share a worker key so an old
// in-flight syscall cannot outlive the worker and race a newer limit write.
type advisorMemoryKnobs struct {
	high  string
	limit string
}

func (p *DynamicPolicy) queueAdvisorMemoryKnobs(rel string, values map[string]string, emitter metrics.MetricEmitter, entryTags ...metrics.MetricTag) error {
	if rel == "" {
		return fmt.Errorf("advisor memory cgroup path is empty")
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == ".." {
			return fmt.Errorf("invalid advisor memory cgroup path %q", rel)
		}
	}
	rel = path.Clean("/" + rel)
	update := advisorMemoryKnobs{}
	if value, ok := values[string(memoryadvisor.ControlKnobKeyMemoryHigh)]; ok {
		high, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("parse memory.high %q: %w", value, err)
		}
		if p.cgroupOps.isCgroup2UnifiedMode() && high != 0 {
			update.high = strconv.FormatInt(high, 10)
			if high < 0 {
				update.high = "max"
			}
		}
	}
	if value, ok := values[string(memoryadvisor.ControlKnobKeyMemoryLimitInBytes)]; ok {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit < -1 {
			return fmt.Errorf("invalid advisor memory limit %q", value)
		}
		update.limit = strconv.FormatInt(limit, 10)
		if limit == -1 {
			if !p.cgroupOps.isCgroup2UnifiedMode() {
				return fmt.Errorf("unlimited advisor memory limit is unsupported in cgroup v1")
			}
			update.limit = "max"
		}
	}
	if update.high == "" && update.limit == "" {
		return nil
	}

	addWork := p.addAsyncWorkFn
	if addWork == nil {
		workers := p.asyncLimitedWorkersMap[memoryPluginAsyncWorkTopicMemoryKnobs]
		if workers == nil {
			return fmt.Errorf("advisor memory knob workers are unavailable")
		}
		addWork = workers.AddWork
	}
	p.advisorMemoryKnobsLock.Lock()
	defer p.advisorMemoryKnobsLock.Unlock()
	stopCh := p.stopCh
	// A new policy lifecycle must not inherit old pending deduplication. Keep
	// the worker itself so an old syscall still serializes with the new target.
	if p.advisorMemoryKnobs == nil || p.advisorMemoryKnobsStopCh != stopCh {
		p.advisorMemoryKnobs = make(map[string]*advisorMemoryKnobs)
		p.advisorMemoryKnobsStopCh = stopCh
	}
	previous := p.advisorMemoryKnobs[rel]
	next := update
	if previous != nil {
		if next.high == "" {
			next.high = previous.high
		}
		if next.limit == "" {
			next.limit = previous.limit
		}
	}
	if previous != nil && *previous == next {
		return nil
	}
	failureMetric := util.MetricNameMemoryHandleAdvisorContainerEntryFailed
	failureTags := append([]metrics.MetricTag(nil), entryTags...)
	if len(failureTags) == 0 {
		failureMetric = util.MetricNameMemoryHandleAdvisorExtraEntryFailed
		failureTags = metrics.ConvertMapToTags(map[string]string{"cgroupPath": rel})
	}
	p.advisorMemoryKnobs[rel] = &next
	work := &asyncworker.Work{
		Name: util.GetAsyncWorkNameByPrefix(rel, memoryPluginAsyncWorkTopicMemoryKnobs),
		UID:  uuid.NewUUID(),
		Fn: func(ctx context.Context) error {
			defer func() {
				p.advisorMemoryKnobsLock.Lock()
				if p.advisorMemoryKnobs[rel] == &next {
					delete(p.advisorMemoryKnobs, rel)
				}
				p.advisorMemoryKnobsLock.Unlock()
			}()
			err := p.applyAdvisorMemoryKnobs(ctx, stopCh, rel, &next, emitter)
			if physicalErr := utilerrors.FilterOut(err, advisorMemoryKnobCancelled); physicalErr != nil {
				_ = emitter.StoreInt64(failureMetric, 1, metrics.MetricTypeNameRaw, failureTags...)
				general.ErrorS(physicalErr, "apply advisor memory knobs failed", "cgroupPath", rel)
			}
			return err
		},
		DeliveredAt: time.Now(),
	}
	if err := addWork(work, asyncworker.DuplicateWorkPolicyOverride); err != nil {
		if previous == nil {
			delete(p.advisorMemoryKnobs, rel)
		} else {
			p.advisorMemoryKnobs[rel] = previous
		}
		return err
	}
	return nil
}

func (p *DynamicPolicy) applyAdvisorMemoryKnobs(ctx context.Context, stopCh <-chan struct{}, rel string, knobs *advisorMemoryKnobs, emitter metrics.MetricEmitter) error {
	limitFile := cgroupcommon.GetMemoryLimitFile(p.cgroupOps.isCgroup2UnifiedMode())
	// Keep high before max, but a knob-specific failure does not revoke independent
	// hard-limit advice. Continuation is fenced by cancellation and cgroup identity.
	var knobErrors []error
	var identity os.FileInfo
	for _, step := range []struct {
		file, value, metric string
	}{
		{"memory.high", knobs.high, util.MetricNameMemoryHandleAdvisorMemoryHigh},
		{limitFile, knobs.limit, util.MetricNameMemoryHandleAdvisorMemoryLimit},
	} {
		if step.value == "" {
			continue
		}
		select {
		case <-stopCh:
			return utilerrors.NewAggregate(append(knobErrors, context.Canceled))
		default:
		}
		if err := ctx.Err(); err != nil {
			return utilerrors.NewAggregate(append(knobErrors, err))
		}
		if p.cgroupOps.statMemoryCgroup != nil {
			current, err := p.cgroupOps.statMemoryCgroup(rel)
			if err != nil {
				return utilerrors.NewAggregate(append(knobErrors, err))
			}
			if identity != nil && !os.SameFile(identity, current) {
				return utilerrors.NewAggregate(append(knobErrors, errAdvisorMemoryCgroupIdentityChanged))
			}
			identity = current
		}
		// A filesystem identity read can itself block; cancellation must be
		// checked again before starting a new write.
		select {
		case <-stopCh:
			return utilerrors.NewAggregate(append(knobErrors, context.Canceled))
		default:
		}
		if err := ctx.Err(); err != nil {
			return utilerrors.NewAggregate(append(knobErrors, err))
		}
		if err := p.cgroupOps.writeMemoryKnob(rel, step.file, step.value); err != nil {
			knobErrors = append(knobErrors, err)
			if advisorMemoryKnobCancelled(err) || errors.Is(err, errAdvisorMemoryCgroupIdentityChanged) || os.IsNotExist(err) {
				return utilerrors.NewAggregate(knobErrors)
			}
			continue
		}
		value, _ := strconv.ParseInt(step.value, 10, 64)
		if step.value == "max" {
			value = -1
		}
		_ = emitter.StoreInt64(step.metric, value, metrics.MetricTypeNameRaw,
			metrics.ConvertMapToTags(map[string]string{"cgroupPath": rel})...)
	}
	return utilerrors.NewAggregate(knobErrors)
}
