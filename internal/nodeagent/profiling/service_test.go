// Copyright 2026 The HuaTuo Authors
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

package profiling

import (
	"context"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/nodeagent/operation"
)

func TestServiceStartClearsStaleMetricResultsOnRequestIDReuse(t *testing.T) {
	manager, err := operation.NewManager(operation.Config{
		MaxConcurrent: 2,
		Lifecycle: operation.LifecyclePolicy{
			LaunchTimeout:           time.Second,
			StopGracePeriod:         time.Second,
			FinalizationTimeout:     time.Second,
			TerminalRetentionPeriod: time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("operation.NewManager() error = %v", err)
	}
	t.Cleanup(func() {
		if err := manager.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown() error = %v", err)
		}
	})

	cfg := testProfilingConfig(t)
	cfg.ProfilerPath = "/bin/true"
	cfg.ResultPublisher = &fakeResultPublisher{}

	svc, err := NewService(manager, cfg)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	// Simulate stale metric_results left over from an earlier expired multi-spec run.
	const reqID = "reused-req-1"
	svc.recordMetricResults(reqID, []MetricResult{
		{ProfileType: "cpu", TracerID: "old-t0", Status: "completed"},
	})
	if got := svc.MetricResults(reqID); len(got) != 1 {
		t.Fatalf("MetricResults() before Start = %+v, want 1 stale entry", got)
	}

	// Starting a new single-metric run with the same requestID must clear the stale entry.
	req := testProfilingRequest()
	req.RequestID = reqID
	_, created, err := svc.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if !created {
		t.Fatal("Start() created = false, want true")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(svc.MetricResults(reqID)) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := svc.MetricResults(reqID); len(got) != 0 {
		t.Fatalf("MetricResults() after Start = %+v, want nil/empty", got)
	}

	// An idempotent retry while the operation is still retained must NOT wipe new results.
	svc.recordMetricResults(reqID, []MetricResult{
		{ProfileType: "cpu", TracerID: "new-t0", Status: "completed"},
	})
	_, created, err = svc.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("idempotent Start() error = %v", err)
	}
	if created {
		t.Fatal("idempotent Start() created = true, want false")
	}
	if got := svc.MetricResults(reqID); len(got) != 1 || got[0].TracerID != "new-t0" {
		t.Fatalf("MetricResults() after idempotent Start = %+v, want preserved new-t0", got)
	}
}

func TestServiceStartPreservesMetricResultsOnRejectedOrIdempotentMultiStart(t *testing.T) {
	t.Run("rejected start due to concurrency limit preserves metric results", func(t *testing.T) {
		manager, err := operation.NewManager(operation.Config{
			MaxConcurrent: 1,
			Lifecycle: operation.LifecyclePolicy{
				LaunchTimeout:           time.Second,
				StopGracePeriod:         time.Second,
				FinalizationTimeout:     time.Second,
				TerminalRetentionPeriod: time.Minute,
			},
		})
		if err != nil {
			t.Fatalf("operation.NewManager() error = %v", err)
		}
		t.Cleanup(func() {
			if err := manager.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown() error = %v", err)
			}
		})

		cfg := testProfilingConfig(t)
		cfg.ProfilerPath = "/bin/sleep"
		cfg.ResultPublisher = &fakeResultPublisher{}

		svc, err := NewService(manager, cfg)
		if err != nil {
			t.Fatalf("NewService() error = %v", err)
		}

		// Occupy the single concurrency slot with a running operation.
		blocker := testProfilingRequest()
		blocker.RequestID = "blocker-op"
		blocker.Duration = 30 * time.Second
		if _, created, err := svc.Start(t.Context(), blocker); err != nil || !created {
			t.Fatalf("blocker Start() = (%v, %v), want (true, nil)", created, err)
		}

		// Record existing metric_results for another requestID that is not in manager.
		const targetID = "retained-results-op"
		svc.recordMetricResults(targetID, []MetricResult{
			{ProfileType: "cpu", TracerID: "retained-results-op-cpu", Status: "completed"},
			{ProfileType: "offcpu:blocked", TracerID: "retained-results-op-off", Status: "completed"},
		})

		// Attempting to start targetID while at capacity fails with ErrLimitExceeded
		// and must NOT wipe its retained metric_results.
		req := testProfilingRequest()
		req.RequestID = targetID
		req.Specs = []MetricSpec{
			{ProfileType: "cpu", TracerID: "retained-results-op-cpu"},
			{ProfileType: "offcpu:blocked", TracerID: "retained-results-op-off"},
		}
		_, created, err := svc.Start(t.Context(), req)
		if err == nil || created {
			t.Fatalf("Start() at capacity = (created=%v, err=%v), want (false, ErrLimitExceeded)", created, err)
		}

		got := svc.MetricResults(targetID)
		if len(got) != 2 || got[0].TracerID != "retained-results-op-cpu" || got[1].TracerID != "retained-results-op-off" {
			t.Fatalf("MetricResults() after rejected Start = %+v, want preserved 2 results", got)
		}
	})

	t.Run("idempotent retry of completed multi-spec task preserves metric results", func(t *testing.T) {
		manager, err := operation.NewManager(operation.Config{
			MaxConcurrent: 2,
			Lifecycle: operation.LifecyclePolicy{
				LaunchTimeout:           time.Second,
				StopGracePeriod:         time.Second,
				FinalizationTimeout:     time.Second,
				TerminalRetentionPeriod: time.Minute,
			},
		})
		if err != nil {
			t.Fatalf("operation.NewManager() error = %v", err)
		}
		t.Cleanup(func() {
			if err := manager.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown() error = %v", err)
			}
		})

		cfg := testProfilingConfig(t)
		cfg.ProfilerPath = "/bin/true"
		cfg.ResultPublisher = &fakeResultPublisher{}

		svc, err := NewService(manager, cfg)
		if err != nil {
			t.Fatalf("NewService() error = %v", err)
		}

		req := testProfilingRequest()
		req.RequestID = "multi-idempotent-1"
		req.Specs = []MetricSpec{
			{ProfileType: "cpu", TracerID: "multi-idempotent-1-cpu"},
			{ProfileType: "offcpu:blocked", TracerID: "multi-idempotent-1-off"},
		}
		_, created, err := svc.Start(t.Context(), req)
		if err != nil || !created {
			t.Fatalf("initial Start() = (created=%v, err=%v), want (true, nil)", created, err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			op, getErr := manager.GetByID(req.RequestID)
			if getErr == nil && op.Status == operation.StatusTerminal {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Record completed results (simulating successful multi-spec finalization)
		// and verify an idempotent retry preserves them.
		svc.recordMetricResults(req.RequestID, []MetricResult{
			{ProfileType: "cpu", TracerID: "multi-idempotent-1-cpu", Status: "completed"},
			{ProfileType: "offcpu:blocked", TracerID: "multi-idempotent-1-off", Status: "completed"},
		})

		op, created, err := svc.Start(t.Context(), req)
		if err != nil {
			t.Fatalf("idempotent Start() error = %v", err)
		}
		if created {
			t.Fatal("idempotent Start() created = true, want false")
		}
		if op == nil || op.RequestID != req.RequestID {
			t.Fatalf("idempotent Start() op = %+v, want requestID %q", op, req.RequestID)
		}
		got := svc.MetricResults(req.RequestID)
		if len(got) != 2 || got[0].Status != "completed" || got[1].Status != "completed" {
			t.Fatalf("MetricResults() after idempotent Start = %+v, want 2 completed results", got)
		}
	})
}
