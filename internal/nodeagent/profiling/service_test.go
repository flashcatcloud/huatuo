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
