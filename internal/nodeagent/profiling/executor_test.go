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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

type fakeResultPublisher struct {
	publishCalls int
}

func (p *fakeResultPublisher) Publish(context.Context, string) error {
	p.publishCalls++
	return nil
}

func TestExecutorClearsExpectedSessionWhenProcessStartFails(t *testing.T) {
	stream, err := toolstream.NewServer(filepath.Join(t.TempDir(), "toolstream.sock"))
	if err != nil {
		t.Fatalf("toolstream.NewServer() error = %v", err)
	}
	process, err := executil.New(executil.Spec{
		Path: filepath.Join(t.TempDir(), "missing-profiler"),
	})
	if err != nil {
		t.Fatalf("executil.New() error = %v", err)
	}
	publisher := &fakeResultPublisher{}
	executor := newExecutor(process, stream, publisher, "job-1")

	if err := executor.Start(t.Context()); err == nil {
		t.Fatal("Start() error = nil")
	}
	if publisher.publishCalls != 0 {
		t.Fatalf("Publish() calls = %d, want 0", publisher.publishCalls)
	}
	if err := stream.ExpectSession(types.ProfilingToolName, "job-1"); err != nil {
		t.Fatalf("ExpectSession() after failed Start error = %v", err)
	}
	stream.CancelSession(types.ProfilingToolName, "job-1")
}

func TestExecutorFinalizeDiscardCancelsSessionWithoutPublishing(t *testing.T) {
	stream, err := toolstream.NewServer(filepath.Join(t.TempDir(), "toolstream.sock"))
	if err != nil {
		t.Fatalf("toolstream.NewServer() error = %v", err)
	}
	process, err := executil.New(executil.Spec{Path: "/bin/true"})
	if err != nil {
		t.Fatalf("executil.New() error = %v", err)
	}
	publisher := &fakeResultPublisher{}
	executor := newExecutor(process, stream, publisher, "job-1")
	if err := stream.ExpectSession(types.ProfilingToolName, "job-1"); err != nil {
		t.Fatalf("ExpectSession() error = %v", err)
	}

	if err := executor.Finalize(t.Context(), operation.FinalizeDiscard); err != nil {
		t.Fatalf("Finalize() error = %v", err)
	}
	if publisher.publishCalls != 0 {
		t.Fatalf("Publish() calls = %d, want 0", publisher.publishCalls)
	}
	if err := stream.ExpectSession(types.ProfilingToolName, "job-1"); err != nil {
		t.Fatalf("ExpectSession() after Finalize error = %v", err)
	}
	stream.CancelSession(types.ProfilingToolName, "job-1")
}

func TestExecutorFinalizeAlwaysClosesProcess(t *testing.T) {
	tests := []struct {
		name    string
		mode    operation.FinalizeMode
		cancel  bool
		wantErr bool
	}{
		{"discard", operation.FinalizeDiscard, false, false},
		{"canceled finalization", operation.FinalizePublish, true, true},
		{"stream failure", operation.FinalizePublish, false, true},
		{"invalid mode", operation.FinalizeMode(255), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream, err := toolstream.NewServer(filepath.Join(t.TempDir(), "toolstream.sock"))
			if err != nil {
				t.Fatal(err)
			}
			process, err := executil.New(executil.Spec{Path: "/bin/true"}, executil.WithMemfdOutput(64, func(string) []string { return nil }))
			if err != nil {
				t.Fatal(err)
			}
			if err := process.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := process.Wait(); err != nil {
				t.Fatal(err)
			}
			publisher := &fakeResultPublisher{}
			executor := newExecutor(process, stream, publisher, "job-1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			err = executor.Finalize(ctx, tt.mode)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Finalize(): %v", err)
			}
			if _, err := process.MemfdOutput(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("MemfdOutput(): %v", err)
			}
			if publisher.publishCalls != 0 {
				t.Fatal("unexpected publication")
			}
		})
	}
}

func TestExecutorClosesProcessWhenSessionRegistrationFails(t *testing.T) {
	process, err := executil.New(executil.Spec{Path: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	executor := newExecutor(process, nil, &fakeResultPublisher{}, "job-1")
	if err := executor.Start(t.Context()); !errors.Is(err, toolstream.ErrNotInitialized) {
		t.Fatalf("Start(): %v", err)
	}
	if err := process.Start(t.Context()); !errors.Is(err, executil.ErrProcessClosed) {
		t.Fatalf("process was not closed: %v", err)
	}
}

type readySignalWriter struct {
	once  sync.Once
	ready chan struct{}
}

func (w *readySignalWriter) Write(data []byte) (int, error) {
	w.once.Do(func() { close(w.ready) })
	return len(data), nil
}

func TestExecutorStopAndFinalizeKeepExecutionSeparate(t *testing.T) {
	for _, trap := range []string{"", "trap 'exit 7' TERM; "} {
		t.Run(trap, func(t *testing.T) {
			stream, err := toolstream.NewServer(filepath.Join(t.TempDir(), "toolstream.sock"))
			if err != nil {
				t.Fatal(err)
			}
			ready := &readySignalWriter{ready: make(chan struct{})}
			process, err := executil.New(executil.Spec{
				Path: "/bin/sh", Args: []string{"-c", trap + "printf ready; while :; do :; done"},
				StopGracePeriod: time.Second,
			}, executil.WithStdout(ready))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := process.Close(); err != nil {
					t.Error(err)
				}
			})
			executor := newExecutor(process, stream, &fakeResultPublisher{}, "stopped-job")
			if err := executor.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-ready.ready:
			case <-time.After(5 * time.Second):
				t.Fatal("profiler did not become ready")
			}
			if err := executor.Stop(t.Context()); err != nil {
				t.Fatalf("operation Stop reported an execution result as cleanup failure: %v", err)
			}
			waitErr := executor.Wait()
			if trap == "" {
				if !errors.Is(waitErr, operation.ErrStopped) {
					t.Fatalf("Wait() = %v, want operation.ErrStopped", waitErr)
				}
			} else {
				var exitErr *exec.ExitError
				if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 7 {
					t.Fatalf("Wait() = %v, want exit 7", waitErr)
				}
			}
			if err := executor.Finalize(t.Context(), operation.FinalizeDiscard); err != nil {
				t.Fatalf("Finalize repeated execution failure: %v", err)
			}
		})
	}
}

func TestSamplerExitCauseWithAndWithoutOutput(t *testing.T) {
	for _, output := range []string{"", "last BPF diagnostic"} {
		process, err := executil.New(executil.Spec{Path: "/bin/sh", Args: []string{"-c", `printf '%s' "$1" >&2; kill -KILL "$$"`, "sampler", output}})
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		err = (&executor{process: process}).Wait()
		var failure *samplerError
		if !errors.As(err, &failure) || !strings.Contains(failure.Unwrap().Error(), "signal: killed") || failure.SamplerOutput() != output {
			t.Fatalf("output %q: unexpected failure %v", output, err)
		}
		if err := process.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

type perIDPublisher struct {
	mu      sync.Mutex
	calls   []string
	failIDs map[string]error
}

func (p *perIDPublisher) Publish(_ context.Context, requestID string) error {
	p.mu.Lock()
	p.calls = append(p.calls, requestID)
	err := p.failIDs[requestID]
	p.mu.Unlock()
	return err
}

func TestExecutorMultiSpecPartialFailureAndIndependentPublish(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "ts.sock")
	stream, err := toolstream.NewServer(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	resultFile := filepath.Join(t.TempDir(), "result.json")
	payload, err := json.Marshal(struct {
		Results []MetricResult `json:"results"`
	}{
		Results: []MetricResult{
			{ProfileType: "cpu", TracerID: "t-0", Status: "completed"},
			{ProfileType: "memory:physical_usage", TracerID: "t-1", Status: "failed", Error: "attach kprobe failed"},
			{ProfileType: "offcpu:blocked", TracerID: "t-2", Status: "completed"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	process, err := executil.New(executil.Spec{Path: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	specs := []MetricSpec{
		{ProfileType: "cpu", TracerID: "t-0"},
		{ProfileType: "memory:physical_usage", TracerID: "t-1"},
		{ProfileType: "offcpu:blocked", TracerID: "t-2"},
	}
	publisher := &perIDPublisher{
		failIDs: map[string]error{"t-2": errors.New("doris write timeout")},
	}
	var recorded []MetricResult
	exec := newMultiExecutor(process, stream, publisher, "rec-1", specs, resultFile, func(res []MetricResult) {
		recorded = res
	})

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	// Simulate completed toolstream sessions for t-0 and t-2 (not t-1, which failed to start).
	for _, tid := range []string{"t-0", "t-2"} {
		client, err := toolstream.NewClient(toolstream.ClientOptions{
			SockPath: sockPath,
			ToolName: types.ProfilingToolName,
			Version:  "1",
			TaskID:   tid,
		})
		if err != nil {
			t.Fatalf("NewClient(%s): %v", tid, err)
		}
		if err := client.End(); err != nil {
			t.Fatalf("End(%s): %v", tid, err)
		}
	}

	start := time.Now()
	if err := exec.Finalize(t.Context(), operation.FinalizePublish); err != nil {
		t.Fatalf("Finalize() error = %v, want nil when >=1 spec succeeded", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Finalize() took %v; expected failed spec t-1 to be canceled immediately without blocking", time.Since(start))
	}

	// Result file should be cleaned up.
	if _, err := os.Stat(resultFile); !os.IsNotExist(err) {
		t.Fatalf("expected result file %s to be removed", resultFile)
	}

	if len(recorded) != 3 {
		t.Fatalf("recorded len = %d, want 3: %+v", len(recorded), recorded)
	}
	if recorded[0].Status != "completed" {
		t.Fatalf("spec 0 = %+v, want completed", recorded[0])
	}
	if recorded[1].Status != "failed" || !strings.Contains(recorded[1].Error, "attach kprobe failed") {
		t.Fatalf("spec 1 = %+v, want failed with kprobe error", recorded[1])
	}
	if recorded[2].Status != "failed" || !strings.Contains(recorded[2].Error, "doris write timeout") {
		t.Fatalf("spec 2 = %+v, want failed with publish error", recorded[2])
	}
}

func TestExecutorMultiSpecFinalizeDiscardNeverMarksCompleted(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "ts.sock")
	stream, err := toolstream.NewServer(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	resultFile := filepath.Join(t.TempDir(), "result.json")
	payload, err := json.Marshal(struct {
		Results []MetricResult `json:"results"`
	}{
		Results: []MetricResult{
			{ProfileType: "cpu", TracerID: "t-0", Status: "completed"},
			{ProfileType: "memory:physical_usage", TracerID: "t-1", Status: "failed", Error: "attach kprobe failed"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	process, err := executil.New(executil.Spec{Path: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	specs := []MetricSpec{
		{ProfileType: "cpu", TracerID: "t-0"},
		{ProfileType: "memory:physical_usage", TracerID: "t-1"},
		{ProfileType: "offcpu:blocked", TracerID: "t-2"},
	}
	publisher := &perIDPublisher{}
	var recorded []MetricResult
	exec := newMultiExecutor(process, stream, publisher, "rec-discard", specs, resultFile, func(res []MetricResult) {
		recorded = res
	})

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	if err := exec.Finalize(t.Context(), operation.FinalizeDiscard); err != nil {
		t.Fatalf("Finalize(FinalizeDiscard) error = %v", err)
	}
	if len(publisher.calls) != 0 {
		t.Fatalf("Publish() calls = %v, want none on FinalizeDiscard", publisher.calls)
	}
	if _, err := os.Stat(resultFile); !os.IsNotExist(err) {
		t.Fatalf("expected result file %s to be removed", resultFile)
	}
	if len(recorded) != 3 {
		t.Fatalf("recorded len = %d, want 3: %+v", len(recorded), recorded)
	}
	if recorded[0].Status != "failed" || recorded[0].Error != "profiling aborted" {
		t.Fatalf("spec 0 = %+v, want failed with 'profiling aborted'", recorded[0])
	}
	if recorded[1].Status != "failed" || recorded[1].Error != "attach kprobe failed" {
		t.Fatalf("spec 1 = %+v, want failed preserving original error", recorded[1])
	}
	if recorded[2].Status != "failed" || recorded[2].Error != "profiling aborted" {
		t.Fatalf("spec 2 = %+v, want failed with 'profiling aborted'", recorded[2])
	}
}

type funcResultPublisher struct {
	publish func(ctx context.Context, requestID string) error
}

func (p *funcResultPublisher) Publish(ctx context.Context, requestID string) error {
	return p.publish(ctx, requestID)
}

func TestExecutorMultiSpecConcurrentPublish(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "ts.sock")
	stream, err := toolstream.NewServer(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	process, err := executil.New(executil.Spec{Path: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	specs := []MetricSpec{
		{ProfileType: "cpu", TracerID: "t-slow"},
		{ProfileType: "offcpu:blocked", TracerID: "t-fast"},
	}

	slowStarted := make(chan struct{})
	fastDone := make(chan struct{})
	publisher := &funcResultPublisher{
		publish: func(ctx context.Context, requestID string) error {
			if requestID == "t-slow" {
				close(slowStarted)
				<-ctx.Done()
				return ctx.Err()
			}
			// Wait until t-slow is actively blocked inside Publish to prove concurrency.
			select {
			case <-slowStarted:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			close(fastDone)
			return nil
		},
	}

	var recorded []MetricResult
	exec := newMultiExecutor(process, stream, publisher, "rec-concurrent", specs, "", func(res []MetricResult) {
		recorded = res
	})

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	for _, tid := range []string{"t-slow", "t-fast"} {
		client, err := toolstream.NewClient(toolstream.ClientOptions{
			SockPath: sockPath,
			ToolName: types.ProfilingToolName,
			Version:  "1",
			TaskID:   tid,
		})
		if err != nil {
			t.Fatalf("NewClient(%s): %v", tid, err)
		}
		if err := client.End(); err != nil {
			t.Fatalf("End(%s): %v", tid, err)
		}
	}

	finalizeCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := exec.Finalize(finalizeCtx, operation.FinalizePublish); err != nil {
		t.Fatalf("Finalize() error = %v, want nil when fast spec succeeds concurrently", err)
	}

	select {
	case <-fastDone:
	default:
		t.Fatal("expected fast publish to complete while slow publish was blocked")
	}

	if len(recorded) != 2 {
		t.Fatalf("recorded len = %d, want 2: %+v", len(recorded), recorded)
	}
	if recorded[0].Status != "failed" || !strings.Contains(recorded[0].Error, context.DeadlineExceeded.Error()) {
		t.Fatalf("spec 0 = %+v, want failed with deadline exceeded", recorded[0])
	}
	if recorded[1].Status != "completed" {
		t.Fatalf("spec 1 = %+v, want completed", recorded[1])
	}
}
