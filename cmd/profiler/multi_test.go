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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/profiler/aggregator"
	pcontext "github.com/ccfos/huatuo/internal/profiler/context"
	"github.com/ccfos/huatuo/internal/profiler/output"
	"github.com/ccfos/huatuo/internal/profiler/registry"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

func TestParseMultiSpecs(t *testing.T) {
	specs, err := parseMultiSpecs([]string{
		"cpu=tr-0",
		"offcpu:blocked=tr-1",
		"offcpu:runqueue=tr-2",
		"offcpu:all=tr-3",
		"memory:physical_alloc=tr-4",
		"memory:physical_usage=tr-5",
		"memory:virtual_alloc=tr-6",
	})
	require.NoError(t, err)
	require.Len(t, specs, 7)

	require.Equal(t, profiling.TypeCPU, specs[0].Type)
	require.Equal(t, profiling.ModeOnCPU, specs[0].Mode)
	require.Equal(t, "tr-0", specs[0].TracerID)

	require.Equal(t, profiling.TypeCPU, specs[1].Type)
	require.Equal(t, profiling.ModeOffCPU, specs[1].Mode)
	require.Equal(t, profiling.OffCPUPhaseBlocked, specs[1].OffCPUPhase)

	require.Equal(t, profiling.OffCPUPhaseRunqueue, specs[2].OffCPUPhase)
	require.Equal(t, profiling.OffCPUPhaseAll, specs[3].OffCPUPhase)

	require.Equal(t, profiling.TypeMemory, specs[4].Type)
	require.Equal(t, profiling.ModePhysicalAlloc, specs[4].Mode)
	require.Equal(t, profiling.ModePhysicalUsage, specs[5].Mode)
	require.Equal(t, profiling.ModeVirtualAlloc, specs[6].Mode)

	badInputs := [][]string{
		{"cpu"},
		{"cpu="},
		{"=tr-0"},
		{"unknown:mode=tr-0"},
		{"cpu=tr-0", "offcpu:blocked=tr-0"}, // duplicate tracer ID
		{"cpu=tr-0", "cpu=tr-1"},            // duplicate profile type
	}
	for _, input := range badInputs {
		_, err := parseMultiSpecs(input)
		require.Error(t, err, "expected error for %v", input)
	}
}

func runValidateCLI(t *testing.T, args []string) error {
	t.Helper()
	app := &cli.App{
		Name:          "profiler",
		AllowExtFlags: true,
		Flags:         appFlags,
		Before:        runBefore,
		Action:        func(*cli.Context) error { return nil },
	}
	return app.Run(append([]string{"profiler"}, args...))
}

func TestValidateMultiSpecCLI(t *testing.T) {
	t.Run("valid native multi-spec with freq", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--thread-group",
			"--duration", "30",
			"--aggr-interval", "10",
			"--freq", "49",
			"--output-format", "remote",
			"--output-storage", "/var/run/huatuo-toolstream.sock",
			"--spec", "cpu=tr-0",
			"--spec", "offcpu:blocked=tr-1",
			"--spec", "memory:physical_usage=tr-2",
		})
		require.NoError(t, err)
	})

	t.Run("rejects non-native language", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "java",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--spec", "cpu=tr-0",
			"--spec", "offcpu:blocked=tr-1",
		})
		require.Error(t, err)
	})

	t.Run("rejects freq without cpu spec", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--freq", "49",
			"--spec", "offcpu:blocked=tr-1",
			"--spec", "offcpu:runqueue=tr-2",
		})
		require.Error(t, err)
	})

	t.Run("rejects mixing --spec with --type", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"-t", "cpu",
			"--spec", "cpu=tr-0",
		})
		require.Error(t, err)
	})

	t.Run("rejects non-remote output-format", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--output-format", "collapsed",
			"--spec", "cpu=tr-0",
			"--spec", "offcpu:blocked=tr-1",
		})
		require.Error(t, err)
	})

	t.Run("rejects cpuid without cpu or offcpu spec", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--output-format", "remote",
			"--output-storage", "/var/run/huatuo-toolstream.sock",
			"--cpuid", "0",
			"--spec", "memory:physical_usage=tr-0",
			"--spec", "memory:virtual_alloc=tr-1",
		})
		require.Error(t, err)
	})

	t.Run("allows cpuid with on-cpu spec", func(t *testing.T) {
		err := runValidateCLI(t, []string{
			"-l", "go",
			"--container-id", "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25",
			"--output-format", "remote",
			"--output-storage", "/var/run/huatuo-toolstream.sock",
			"--cpuid", "0",
			"--spec", "cpu=tr-0",
			"--spec", "memory:physical_usage=tr-1",
		})
		require.NoError(t, err)
	})
}

type noopAggregator struct{}

func (noopAggregator) Aggregate(any)                                   {}
func (noopAggregator) Snapshot(*pcontext.ProfilerContext) (any, error) { return nil, nil }
func (noopAggregator) Reset()                                          {}
func (noopAggregator) OutputFormatter() output.Formatter               { return nil }

type stubMultiProfiler struct {
	startErr      error
	loopErr       error
	exitOnLoop    bool
	onStart       func() error
	onLoopEntered func()
	onStop        func()
}

func (p *stubMultiProfiler) Start(*pcontext.ProfilerContext) error {
	if p.onStart != nil {
		return p.onStart()
	}
	return p.startErr
}

func (p *stubMultiProfiler) ReadDataLoop(ctx context.Context, _ func(any)) error {
	if p.onLoopEntered != nil {
		p.onLoopEntered()
	}
	if p.loopErr != nil {
		return p.loopErr
	}
	if p.exitOnLoop {
		return nil
	}
	<-ctx.Done()
	return nil
}

func (p *stubMultiProfiler) Stop(*pcontext.ProfilerContext) error {
	if p.onStop != nil {
		p.onStop()
	}
	return nil
}

func TestExecuteMultiUnitsPartialFailureAndCleanupOrder(t *testing.T) {
	resultFile := filepath.Join(t.TempDir(), "results.json")

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pctx0 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, Duration: 0, TracerID: "t-0"}
	pctx1 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, Duration: 0, TracerID: "t-1"}

	units := []*multiRunUnit{
		{
			profiler: &stubMultiProfiler{
				exitOnLoop: true,
				onStop:     func() { record("stop-unit-0") },
			},
			startCtx: pctx0,
			specs: []multiRunSpec{
				{
					index: 0,
					spec:  multiSpec{ProfileType: "cpu", TracerID: "t-0", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
					pctx:  pctx0,
					pipe:  aggregator.NewPipeline(pctx0, noopAggregator{}),
				},
			},
		},
		{
			profiler: &stubMultiProfiler{
				startErr: errors.New("attach kprobe failed"),
			},
			startCtx: pctx1,
			specs: []multiRunSpec{
				{
					index: 1,
					spec:  multiSpec{ProfileType: "memory:physical_usage", TracerID: "t-1", Type: profiling.TypeMemory, Mode: profiling.ModePhysicalUsage},
					pctx:  pctx1,
					pipe:  aggregator.NewPipeline(pctx1, noopAggregator{}),
				},
			},
		},
	}

	err := executeMultiUnits(ctx, cancel, 0, 2, units, nil, resultFile, func() {
		record("close-shared")
	})
	require.NoError(t, err)

	require.Equal(t, []string{"stop-unit-0", "close-shared"}, events)

	raw, readErr := os.ReadFile(resultFile)
	require.NoError(t, readErr)
	var report multiResultFile
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Len(t, report.Results, 2)
	require.Equal(t, "completed", report.Results[0].Status)
	require.Equal(t, "t-0", report.Results[0].TracerID)
	require.Equal(t, "failed", report.Results[1].Status)
	require.Equal(t, "t-1", report.Results[1].TracerID)
	require.Contains(t, report.Results[1].Error, "attach kprobe failed")
}

func TestExecuteMultiUnitsAllFailedReturnsError(t *testing.T) {
	resultFile := filepath.Join(t.TempDir(), "results.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pctx0 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, TracerID: "t-0"}
	units := []*multiRunUnit{
		{
			profiler: &stubMultiProfiler{startErr: errors.New("boom")},
			startCtx: pctx0,
			specs: []multiRunSpec{
				{
					index: 0,
					spec:  multiSpec{ProfileType: "cpu", TracerID: "t-0", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
					pctx:  pctx0,
					pipe:  aggregator.NewPipeline(pctx0, noopAggregator{}),
				},
			},
		},
	}

	err := executeMultiUnits(ctx, cancel, 0, 1, units, nil, resultFile, nil)
	require.Error(t, err)

	raw, readErr := os.ReadFile(resultFile)
	require.NoError(t, readErr)
	var report multiResultFile
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Len(t, report.Results, 1)
	require.Equal(t, "failed", report.Results[0].Status)
}

func TestExecuteMultiUnitsContextCancelMarksFailedAndSkipsEnd(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "ts.sock")
	srv, err := toolstream.NewServer(sockPath)
	require.NoError(t, err)
	require.NoError(t, srv.Start())
	t.Cleanup(func() { _ = srv.Close() })
	require.NoError(t, srv.ExpectSession(types.ProfilingToolName, "t-cancel"))

	tsClient, err := toolstream.NewClient(toolstream.ClientOptions{
		SockPath: sockPath,
		ToolName: types.ProfilingToolName,
		Version:  "1",
		TaskID:   "t-cancel",
	})
	require.NoError(t, err)

	resultFile := filepath.Join(t.TempDir(), "results.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	loopEntered := make(chan struct{})
	pctx0 := &pcontext.ProfilerContext{
		Ctx:              ctx,
		Cancel:           cancel,
		OutputFormat:     output.FormatRemote,
		ToolstreamClient: tsClient,
		Duration:         30,
		TracerID:         "t-cancel",
	}
	units := []*multiRunUnit{
		{
			profiler: &stubMultiProfiler{
				onLoopEntered: func() { close(loopEntered) },
			},
			startCtx: pctx0,
			specs: []multiRunSpec{
				{
					index:    0,
					spec:     multiSpec{ProfileType: "cpu", TracerID: "t-cancel", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
					pctx:     pctx0,
					pipe:     aggregator.NewPipeline(pctx0, noopAggregator{}),
					tsClient: tsClient,
				},
			},
		},
	}

	go func() {
		<-loopEntered
		cancel()
	}()

	runErr := executeMultiUnits(ctx, cancel, 30, 1, units, nil, resultFile, nil)
	require.ErrorIs(t, runErr, context.Canceled)

	raw, readErr := os.ReadFile(resultFile)
	require.NoError(t, readErr)
	var report multiResultFile
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Len(t, report.Results, 1)
	require.Equal(t, "failed", report.Results[0].Status)
	require.Equal(t, context.Canceled.Error(), report.Results[0].Error)

	// Because End() was skipped on cancellation, AwaitSession must NOT succeed.
	awaitCtx, awaitCancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer awaitCancel()
	require.Error(t, srv.AwaitSession(awaitCtx, types.ProfilingToolName, "t-cancel"))
}

func TestWriteMultiResultFileErrorsAndCleansTempFile(t *testing.T) {
	t.Run("missing directory returns error without fallback", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-dir", "results.json")
		err := writeMultiResultFile(missing, []multiSpecResult{{ProfileType: "cpu", TracerID: "t-0", Status: "completed"}})
		require.Error(t, err)
	})

	t.Run("rename failure removes temp file", func(t *testing.T) {
		dir := t.TempDir()
		targetDir := filepath.Join(dir, "existing-dir")
		require.NoError(t, os.MkdirAll(filepath.Join(targetDir, "nested"), 0o755))

		err := writeMultiResultFile(targetDir, []multiSpecResult{{ProfileType: "cpu", TracerID: "t-0", Status: "completed"}})
		require.Error(t, err)

		entries, readErr := os.ReadDir(dir)
		require.NoError(t, readErr)
		for _, e := range entries {
			require.NotContains(t, e.Name(), ".huatuo-multi-result-", "leftover temp file %q", e.Name())
		}
	})
}

func TestExecuteMultiUnitsStartsReadLoopBeforeNextUnitStarts(t *testing.T) {
	resultFile := filepath.Join(t.TempDir(), "results.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	unit0LoopEntered := make(chan struct{})
	pctx0 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, TracerID: "t-0"}
	pctx1 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, TracerID: "t-1"}

	units := []*multiRunUnit{
		{
			profiler: &stubMultiProfiler{
				exitOnLoop:    true,
				onLoopEntered: func() { close(unit0LoopEntered) },
			},
			startCtx: pctx0,
			specs: []multiRunSpec{
				{
					index: 0,
					spec:  multiSpec{ProfileType: "cpu", TracerID: "t-0", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
					pctx:  pctx0,
					pipe:  aggregator.NewPipeline(pctx0, noopAggregator{}),
				},
			},
		},
		{
			profiler: &stubMultiProfiler{
				exitOnLoop: true,
				onStart: func() error {
					select {
					case <-unit0LoopEntered:
						return nil
					case <-time.After(2 * time.Second):
						return errors.New("unit 0 ReadDataLoop did not start before unit 1 Start()")
					}
				},
			},
			startCtx: pctx1,
			specs: []multiRunSpec{
				{
					index: 1,
					spec:  multiSpec{ProfileType: "offcpu:blocked", TracerID: "t-1", Type: profiling.TypeCPU, Mode: profiling.ModeOffCPU, OffCPUPhase: profiling.OffCPUPhaseBlocked},
					pctx:  pctx1,
					pipe:  aggregator.NewPipeline(pctx1, noopAggregator{}),
				},
			},
		},
	}

	require.NoError(t, executeMultiUnits(ctx, cancel, 0, 2, units, nil, resultFile, nil))

	raw, readErr := os.ReadFile(resultFile)
	require.NoError(t, readErr)
	var report multiResultFile
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Len(t, report.Results, 2)
	require.Equal(t, "completed", report.Results[0].Status)
	require.Equal(t, "completed", report.Results[1].Status)
}

func TestExecuteMultiUnitsSimultaneousCancelAndAllLoopsDone(t *testing.T) {
	// Run multiple iterations so Go's pseudo-random select hits both cases when
	// ctx.Done() and allLoopsDone are simultaneously ready.
	for i := 0; i < 50; i++ {
		resultFile := filepath.Join(t.TempDir(), "results.json")
		ctx, cancel := context.WithCancel(t.Context())

		pctx0 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, Duration: 30, TracerID: "t-race"}
		units := []*multiRunUnit{
			{
				profiler: &stubMultiProfiler{
					exitOnLoop: true,
					onStart: func() error {
						// Cancel right after unit starts so both ctx.Done() and allLoopsDone
						// become ready before/at the select.
						cancel()
						return nil
					},
				},
				startCtx: pctx0,
				specs: []multiRunSpec{
					{
						index: 0,
						spec:  multiSpec{ProfileType: "cpu", TracerID: "t-race", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
						pctx:  pctx0,
						pipe:  aggregator.NewPipeline(pctx0, noopAggregator{}),
					},
				},
			},
		}

		err := executeMultiUnits(ctx, cancel, 30, 1, units, nil, resultFile, nil)
		require.ErrorIs(t, err, context.Canceled, "iter %d: canceled run must never be misclassified as completed", i)

		raw, readErr := os.ReadFile(resultFile)
		require.NoError(t, readErr)
		var report multiResultFile
		require.NoError(t, json.Unmarshal(raw, &report))
		require.Len(t, report.Results, 1)
		require.Equal(t, "failed", report.Results[0].Status, "iter %d", i)
		require.Equal(t, context.Canceled.Error(), report.Results[0].Error, "iter %d", i)
	}
}

func TestExecuteMultiUnitsCancelMidStartupSkipsRemainingUnits(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "ts.sock")
	srv, err := toolstream.NewServer(sockPath)
	require.NoError(t, err)
	require.NoError(t, srv.Start())
	t.Cleanup(func() { _ = srv.Close() })
	require.NoError(t, srv.ExpectSession(types.ProfilingToolName, "t-1"))

	tsClient1, err := toolstream.NewClient(toolstream.ClientOptions{
		SockPath: sockPath,
		ToolName: types.ProfilingToolName,
		Version:  "1",
		TaskID:   "t-1",
	})
	require.NoError(t, err)

	resultFile := filepath.Join(t.TempDir(), "results.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	unit1Started := false
	pctx0 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, Duration: 30, TracerID: "t-0"}
	pctx1 := &pcontext.ProfilerContext{Ctx: ctx, Cancel: cancel, OutputFormat: output.FormatRemote, Duration: 30, TracerID: "t-1", ToolstreamClient: tsClient1}

	units := []*multiRunUnit{
		{
			profiler: &stubMultiProfiler{
				onStart: func() error {
					cancel()
					return nil
				},
			},
			startCtx: pctx0,
			specs: []multiRunSpec{
				{
					index: 0,
					spec:  multiSpec{ProfileType: "cpu", TracerID: "t-0", Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU},
					pctx:  pctx0,
					pipe:  aggregator.NewPipeline(pctx0, noopAggregator{}),
				},
			},
		},
		{
			profiler: &stubMultiProfiler{
				onStart: func() error {
					unit1Started = true
					return nil
				},
			},
			startCtx: pctx1,
			specs: []multiRunSpec{
				{
					index:    1,
					spec:     multiSpec{ProfileType: "offcpu:blocked", TracerID: "t-1", Type: profiling.TypeCPU, Mode: profiling.ModeOffCPU, OffCPUPhase: profiling.OffCPUPhaseBlocked},
					pctx:     pctx1,
					pipe:     aggregator.NewPipeline(pctx1, noopAggregator{}),
					tsClient: tsClient1,
				},
			},
		},
	}

	runErr := executeMultiUnits(ctx, cancel, 30, 2, units, nil, resultFile, nil)
	require.ErrorIs(t, runErr, context.Canceled)
	require.False(t, unit1Started, "unit 1 must not start after ctx was canceled during unit 0 startup")

	raw, readErr := os.ReadFile(resultFile)
	require.NoError(t, readErr)
	var report multiResultFile
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Len(t, report.Results, 2)
	require.Equal(t, "failed", report.Results[0].Status)
	require.Equal(t, "failed", report.Results[1].Status)
	require.Equal(t, context.Canceled.Error(), report.Results[1].Error)

	// Unit 1's tsClient must have been closed without End(), so AwaitSession fails.
	awaitCtx, awaitCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer awaitCancel()
	require.Error(t, srv.AwaitSession(awaitCtx, types.ProfilingToolName, "t-1"))
}

var _ registry.Profiler = (*stubMultiProfiler)(nil)
