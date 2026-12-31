// Copyright 2025, 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package registry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiler/aggregator"
	pcontext "github.com/ccfos/huatuo/internal/profiler/context"
	"github.com/ccfos/huatuo/pkg/profiling"
)

// ProfilerMeta groups identity fields (used as registry keys) and the
// Profiler/Aggregator behavior pair driven by Profile.
type ProfilerMeta struct {
	Type           profiling.Type
	Implementation profiling.Implementation
	Description    string

	Impl          Profiler
	NewImpl       func() Profiler
	NewAggregator func(*pcontext.ProfilerContext) (aggregator.Aggregator, error)
}

// NewProfiler returns a fresh Profiler instance when NewImpl is configured,
// falling back to the legacy singleton Impl otherwise.
func (m ProfilerMeta) NewProfiler() Profiler {
	if m.NewImpl != nil {
		return m.NewImpl()
	}
	return m.Impl
}

// Profiler is the sampling lifecycle. Aggregator ownership stays with Profile
// so streaming (eBPF, async-profiler tail) and one-shot (py-spy) providers
// share one shape. Streaming providers initialize their event inputs in Start,
// so ReadDataLoop only consumes data. ReadDataLoop returns when ctx is canceled
// or sampling completes naturally, and its error surfaces through Profile.
type Profiler interface {
	Start(pctx *pcontext.ProfilerContext) error
	ReadDataLoop(ctx context.Context, enqueue func(any)) error
	Stop(pctx *pcontext.ProfilerContext) error
}

// Registration is init-time only; profilerRegistry is read without locking
// after init() ordering finishes. Do not call Register from request paths.
var profilerRegistry = map[profiling.Implementation]map[profiling.Type]ProfilerMeta{}

// Register adds meta to the registry keyed by implementation and profile type.
// Duplicate pairs panic because registration happens only during init.
func Register(meta ProfilerMeta) {
	if profilerRegistry[meta.Implementation] == nil {
		profilerRegistry[meta.Implementation] = make(map[profiling.Type]ProfilerMeta)
	}

	if _, dup := profilerRegistry[meta.Implementation][meta.Type]; dup {
		panic(fmt.Sprintf("registry: duplicate profiler %s/%s", meta.Implementation, meta.Type))
	}

	profilerRegistry[meta.Implementation][meta.Type] = meta
}

func Get(implementation profiling.Implementation, typ profiling.Type) (ProfilerMeta, error) {
	if meta, ok := profilerRegistry[implementation][typ]; ok {
		return meta, nil
	}

	return ProfilerMeta{}, fmt.Errorf("no profiler for implementation=%q type=%q", implementation, typ)
}

// Profile blocks until cleanup completes so resources are guaranteed released.
// ReadDataLoop returning on its own is a legitimate stop reason — one-shot
// samplers (py-spy) finish before the duration timer fires.
func Profile(pctx *pcontext.ProfilerContext, p ProfilerMeta) error {
	aggr, aggrErr := p.NewAggregator(pctx)
	if aggrErr != nil {
		return fmt.Errorf("create aggregator: %w", aggrErr)
	}
	pipe := aggregator.NewPipeline(pctx, aggr)
	pipe.Start()
	log.Info("aggregator started")

	impl := p.NewProfiler()
	if err := impl.Start(pctx); err != nil {
		pipe.Stop()
		pctx.Cancel()

		return fmt.Errorf("start profiler: %w", err)
	}

	loopDone := make(chan error, 1)
	acknowledged, confirmsDelivery := impl.(interface {
		ReadDataLoopAcknowledged(ctx context.Context, enqueue func(any) error) error
	})
	go func() {
		if confirmsDelivery {
			loopDone <- acknowledged.ReadDataLoopAcknowledged(pctx.Ctx, pipe.EnqueueAcknowledged)
			return
		}
		loopDone <- impl.ReadDataLoop(pctx.Ctx, pipe.Enqueue)
	}()
	// Native integration tests use this exact message as the barrier before
	// releasing target workloads. Do not remove, rename, or move this log.
	log.Info("data reading loop started")

	var deadline <-chan time.Time

	_, managesDuration := impl.(interface{ ManagesDuration() })
	if pctx.Duration > 0 && !managesDuration {
		t := time.NewTimer(time.Duration(pctx.Duration) * time.Second)
		defer t.Stop()

		deadline = t.C
	}

	var (
		err     error
		loopErr error
		looped  bool
	)

	select {
	case <-deadline:
		log.Info("profiler auto-stop by duration")
	case <-pctx.Ctx.Done():
		err = pctx.Ctx.Err()
		log.Infof("profiler stop by context: %v", err)
	case loopErr = <-loopDone:
		looped = true
		log.Infof("profiler stop by loop exit: %v", loopErr)
	}

	// Cancel first so ReadDataLoop exits before Stop closes BPF/file handles
	// the loop may still be reading from.
	pctx.Cancel()

	if !looped {
		loopErr = <-loopDone
	}
	log.Info("data reading loop ended")

	if stopErr := impl.Stop(pctx); stopErr != nil {
		log.Errorf("profiler stop: %v", stopErr)
	}

	pipe.Stop()

	if loopErr == nil && !pipe.HasExportError() {
		if cleaner, ok := impl.(interface{ CleanupSession() error }); ok {
			if cleanupErr := cleaner.CleanupSession(); cleanupErr != nil {
				log.Errorf("profiler cleanup session: %v", cleanupErr)
			}
		}
	}

	if confirmsDelivery {
		// A cancellation must not hide a failed final Java window delivery.
		return errors.Join(err, loopErr)
	}
	if err == nil {
		return loopErr
	}
	return err
}
