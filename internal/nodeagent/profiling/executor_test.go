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
	exec := newMultiExecutor(process, stream, publisher, "rec-1", specs, "", resultFile, func(res []MetricResult) {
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
	if recorded[2].Status != "failed" || recorded[2].Error != "publish failed: storage backend error" {
		t.Fatalf("spec 2 = %+v, want failed with sanitized publish error", recorded[2])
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
	exec := newMultiExecutor(process, stream, publisher, "rec-discard", specs, "", resultFile, func(res []MetricResult) {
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
	exec := newMultiExecutor(process, stream, publisher, "rec-concurrent", specs, "", "", func(res []MetricResult) {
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

func TestExecutorMultiSpecResultFileSafetyAndPrivateDirCleanup(t *testing.T) {
	t.Run("oversized result file is rejected and private dir is removed", func(t *testing.T) {
		privateDir, err := os.MkdirTemp("", "huatuo-multi-test-*")
		if err != nil {
			t.Fatal(err)
		}
		resultFile := filepath.Join(privateDir, "result.json")
		oversized := `{"results":[{"profile_type":"cpu","tracer_id":"t-0","status":"failed","error":"` + strings.Repeat("a", (1<<20)+128) + `"}]}`
		if err := os.WriteFile(resultFile, []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}

		exec := &executor{resultDir: privateDir, resultFile: resultFile}
		if got := exec.readAndRemoveResultFile(); got != nil {
			t.Fatalf("readAndRemoveResultFile(oversized) = %+v, want nil", got)
		}
		if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
			t.Fatalf("expected private dir %s to be removed, stat err = %v", privateDir, err)
		}
	})

	t.Run("non-regular result file (directory) is rejected and private dir is removed", func(t *testing.T) {
		privateDir, err := os.MkdirTemp("", "huatuo-multi-test-*")
		if err != nil {
			t.Fatal(err)
		}
		nonRegular := filepath.Join(privateDir, "result.json")
		if err := os.Mkdir(nonRegular, 0o700); err != nil {
			t.Fatal(err)
		}
		exec := &executor{resultDir: privateDir, resultFile: nonRegular}
		if got := exec.readAndRemoveResultFile(); got != nil {
			t.Fatalf("readAndRemoveResultFile(dir) = %+v, want nil", got)
		}
		if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
			t.Fatalf("expected private dir %s to be removed, stat err = %v", privateDir, err)
		}
	})

	t.Run("missing result file returns nil and private dir is removed", func(t *testing.T) {
		privateDir, err := os.MkdirTemp("", "huatuo-multi-test-*")
		if err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(privateDir, "result.json")
		exec := &executor{resultDir: privateDir, resultFile: missing}
		if got := exec.readAndRemoveResultFile(); got != nil {
			t.Fatalf("readAndRemoveResultFile(missing) = %+v, want nil", got)
		}
		if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
			t.Fatalf("expected private dir %s to be removed, stat err = %v", privateDir, err)
		}
	})

	t.Run("private dir is removed when process start fails", func(t *testing.T) {
		stream, err := toolstream.NewServer(filepath.Join(t.TempDir(), "ts.sock"))
		if err != nil {
			t.Fatal(err)
		}
		privateDir, err := os.MkdirTemp("", "huatuo-multi-startfail-*")
		if err != nil {
			t.Fatal(err)
		}
		resultFile := filepath.Join(privateDir, "result.json")
		process, err := executil.New(executil.Spec{Path: filepath.Join(t.TempDir(), "missing-profiler")})
		if err != nil {
			t.Fatal(err)
		}
		specs := []MetricSpec{
			{ProfileType: "cpu", TracerID: "rec-sf-0"},
			{ProfileType: "offcpu:blocked", TracerID: "rec-sf-1"},
		}
		exec := newMultiExecutor(process, stream, &perIDPublisher{}, "rec-sf", specs, privateDir, resultFile, nil)
		if err := exec.Start(t.Context()); err == nil {
			t.Fatal("Start() error = nil, want failure")
		}
		if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
			t.Fatalf("expected private dir %s to be removed on Start failure, stat err = %v", privateDir, err)
		}
	})
}

func TestExecutorMultiSpecFailedAwaitDoesNotCancelNewSession(t *testing.T) {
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
		{ProfileType: "cpu", TracerID: "rec-m1-0"},
		{ProfileType: "offcpu:blocked", TracerID: "rec-m1-1"},
	}
	publisher := &perIDPublisher{}
	exec := newMultiExecutor(process, stream, publisher, "rec-m1", specs, "", "", nil)

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	// Simulate rec-m1-1's original session being gone before Finalize so its
	// AwaitSession fails immediately while rec-m1-0 is still awaiting.
	stream.CancelSession(types.ProfilingToolName, "rec-m1-1")

	go func() {
		time.Sleep(40 * time.Millisecond)
		// Register a NEW session with the same tracer ID while Finalize is in progress.
		_ = stream.ExpectSession(types.ProfilingToolName, "rec-m1-1")
		// Now let rec-m1-0 finish.
		client, err := toolstream.NewClient(toolstream.ClientOptions{
			SockPath: sockPath,
			ToolName: types.ProfilingToolName,
			Version:  "1",
			TaskID:   "rec-m1-0",
		})
		if err == nil {
			_ = client.End()
		}
	}()

	if err := exec.Finalize(t.Context(), operation.FinalizePublish); err != nil {
		t.Fatalf("Finalize() error = %v, want nil (rec-m1-0 succeeded)", err)
	}

	// The newly registered rec-m1-1 session must still be active (not canceled by Finalize).
	client, err := toolstream.NewClient(toolstream.ClientOptions{
		SockPath: sockPath,
		ToolName: types.ProfilingToolName,
		Version:  "1",
		TaskID:   "rec-m1-1",
	})
	if err != nil {
		t.Fatalf("NewClient(new rec-m1-1): %v", err)
	}
	if err := client.End(); err != nil {
		t.Fatalf("End(new rec-m1-1): %v", err)
	}
	awaitCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := stream.AwaitSession(awaitCtx, types.ProfilingToolName, "rec-m1-1"); err != nil {
		t.Fatalf("AwaitSession(new rec-m1-1) error = %v; failed await must not cancel newly registered session", err)
	}
}

func TestExecutorMultiSpecIndependentAwaitAndPublish(t *testing.T) {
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
		{ProfileType: "cpu", TracerID: "rec-m2-0"},
		{ProfileType: "offcpu:blocked", TracerID: "rec-m2-1"},
	}

	publishedFast := make(chan struct{})
	publisher := &funcResultPublisher{
		publish: func(ctx context.Context, requestID string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if requestID == "rec-m2-0" {
				close(publishedFast)
			}
			return nil
		},
	}

	var recorded []MetricResult
	exec := newMultiExecutor(process, stream, publisher, "rec-m2", specs, "", "", func(res []MetricResult) {
		recorded = res
	})

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	// Only finish rec-m2-0; leave rec-m2-1 stalled in AwaitSession until finalizeCtx expires.
	client, err := toolstream.NewClient(toolstream.ClientOptions{
		SockPath: sockPath,
		ToolName: types.ProfilingToolName,
		Version:  "1",
		TaskID:   "rec-m2-0",
	})
	if err != nil {
		t.Fatalf("NewClient(rec-m2-0): %v", err)
	}
	if err := client.End(); err != nil {
		t.Fatalf("End(rec-m2-0): %v", err)
	}

	finalizeCtx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := exec.Finalize(finalizeCtx, operation.FinalizePublish); err != nil {
		t.Fatalf("Finalize() error = %v, want nil when rec-m2-0 completes independently", err)
	}

	select {
	case <-publishedFast:
	default:
		t.Fatal("expected rec-m2-0 to publish before rec-m2-1 stalled out finalizeCtx")
	}

	if len(recorded) != 2 {
		t.Fatalf("recorded len = %d, want 2: %+v", len(recorded), recorded)
	}
	if recorded[0].Status != "completed" {
		t.Fatalf("spec 0 = %+v, want completed", recorded[0])
	}
	if recorded[1].Status != "failed" {
		t.Fatalf("spec 1 = %+v, want failed", recorded[1])
	}
}

func TestExecutorMultiSpecSanitizesAndBoundsMetricErrors(t *testing.T) {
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
	longFileErr := "attach failed at http://10.0.0.5:8030/api/secret?token=abc\nline2\r\n" + strings.Repeat("z", 1024)
	payload, err := json.Marshal(struct {
		Results []MetricResult `json:"results"`
	}{
		Results: []MetricResult{
			{ProfileType: "cpu", TracerID: "rec-m5-0", Status: "failed", Error: longFileErr},
			{ProfileType: "offcpu:blocked", TracerID: "rec-m5-1", Status: "completed"},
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
		{ProfileType: "cpu", TracerID: "rec-m5-0"},
		{ProfileType: "offcpu:blocked", TracerID: "rec-m5-1"},
	}
	publisher := &perIDPublisher{
		failIDs: map[string]error{
			"rec-m5-1": errors.New("Post \"http://doris-fe.internal:8030/api/db/tbl/_stream_load\": status 500\nbody: " + strings.Repeat("x", 1024)),
		},
	}
	var recorded []MetricResult
	exec := newMultiExecutor(process, stream, publisher, "rec-m5", specs, "", resultFile, func(res []MetricResult) {
		recorded = res
	})

	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := exec.Wait(); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	client, err := toolstream.NewClient(toolstream.ClientOptions{
		SockPath: sockPath,
		ToolName: types.ProfilingToolName,
		Version:  "1",
		TaskID:   "rec-m5-1",
	})
	if err != nil {
		t.Fatalf("NewClient(rec-m5-1): %v", err)
	}
	if err := client.End(); err != nil {
		t.Fatalf("End(rec-m5-1): %v", err)
	}

	_ = exec.Finalize(t.Context(), operation.FinalizePublish)
	if len(recorded) != 2 {
		t.Fatalf("recorded len = %d, want 2", len(recorded))
	}
	for i, r := range recorded {
		if r.Status != "failed" || r.Error == "" {
			t.Fatalf("spec %d = %+v, want failed with non-empty sanitized error", i, r)
		}
		if len(r.Error) > 256 {
			t.Errorf("spec %d error length = %d, want <= 256: %q", i, len(r.Error), r.Error)
		}
		if strings.ContainsAny(r.Error, "\r\n") {
			t.Errorf("spec %d error contains newline: %q", i, r.Error)
		}
		if strings.Contains(r.Error, "http://") || strings.Contains(r.Error, "doris-fe.internal") || strings.Contains(r.Error, "10.0.0.5") {
			t.Errorf("spec %d error leaked internal URL: %q", i, r.Error)
		}
	}
}
