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

package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/cgroups"
	cgrouppaths "github.com/ccfos/huatuo/internal/cgroups/paths"
	"github.com/ccfos/huatuo/internal/profiler"
	pcontext "github.com/ccfos/huatuo/internal/profiler/context"

	"github.com/stretchr/testify/require"
)

func TestResolvePythonPidsExplicitTargets(t *testing.T) {
	pctx := &pcontext.ProfilerContext{PIDs: []int{123, 456}}

	pids, total, err := resolvePythonPids(pctx)
	require.NoError(t, err)
	require.Equal(t, []int{123, 456}, pids)
	require.Equal(t, 2, total)
}

func TestPythonRootPids(t *testing.T) {
	parents := map[int]int{
		100: 1,
		101: 100,
		102: 101,
		200: 1,
		201: 200,
	}
	parentPID := func(pid int) (int, error) {
		return parents[pid], nil
	}

	roots, err := pythonRootPids([]int{100, 101, 102, 200, 201}, parentPID)
	require.NoError(t, err)
	require.Equal(t, []int{100, 200}, roots)
}

func TestPythonRootPidsDetectsParentCycle(t *testing.T) {
	parents := map[int]int{100: 200, 200: 100}
	parentPID := func(pid int) (int, error) {
		return parents[pid], nil
	}

	_, err := pythonRootPids([]int{100}, parentPID)
	require.EqualError(t, err, "resolve Python target PID 100 ancestry: process parent cycle at PID 100")
}

func TestBuildPySpyArgs(t *testing.T) {
	require.Equal(t, []string{
		"record",
		"-d", "10",
		"-f", "raw",
		"-r", "99",
		"--subprocesses",
		"-o", "/proc/self/fd/3",
		"-p", "123",
	}, buildPySpyArgs(123, "10", "99", "/proc/self/fd/3"))
}

func TestPythonCPUProfilerReadDataLoopUsesOnlyMemfdSamples(t *testing.T) {
	tests := []struct {
		name    string
		sample  string
		exit    int
		wantErr string
	}{
		{name: "samples with status messages", sample: "work (app.py:10) 3\n"},
		{name: "no samples"},
		{name: "whitespace", sample: " \n"},
		{name: "malformed", sample: "not-a-stack\n", wantErr: "malformed sample output"},
		{name: "failed command", sample: "partial 3\n", exit: 7, wantErr: "exit status 7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolDir := writeFakePySpy(t, tt.sample, tt.exit)
			p := &pythonCPUProfiler{
				duration: 1,
				freq:     99,
				toolPath: toolDir,
				pids:     []int{123, 456},
			}
			var samples []profiler.SampleOutput
			err := p.ReadDataLoop(t.Context(), func(sample any) {
				output, ok := sample.(profiler.SampleOutput)
				require.True(t, ok, "unexpected sample type %T", sample)
				samples = append(samples, output)
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.exit != 0 {
					require.ErrorContains(t, err, "tool warning")
				}
				require.Empty(t, samples)
				return
			}
			require.NoError(t, err)
			if strings.TrimSpace(tt.sample) == "" {
				require.Empty(t, samples)
				return
			}
			require.ElementsMatch(t, []profiler.SampleOutput{
				{PID: 123, Output: tt.sample},
				{PID: 456, Output: tt.sample},
			}, samples)
		})
	}
}

func TestRunPySpyPreservesExitError(t *testing.T) {
	results := runPySpy(t.Context(), []int{123}, 1, 99, writeFakePySpy(t, "partial 3\n", 7))
	require.Len(t, results, 1)
	var exitErr *exec.ExitError
	if !errors.As(results[0].Err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("runPySpy() error = %v, want exit status 7", results[0].Err)
	}
	require.Empty(t, results[0].Output)
	require.Contains(t, string(results[0].Diagnostics), "tool warning\n")
}

func writeFakePySpy(t *testing.T, sample string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	toolPath := filepath.Join(dir, "py-spy")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
	if [ "$1" = '-o' ]; then
		output=$2
		break
	fi
	shift
done
printf '%%s' '%s' > "$output"
printf 'py-spy> Sampling process 99 times a second. Press Control-C to exit.\n'
printf 'py-spy> Wrote raw flamegraph data. Samples: 0 Errors: 0\n'
printf 'py-spy> You can use the flamegraph.pl script to generate a SVG\n'
printf 'tool warning\n' >&2
exit %d
`, sample, exitCode)
	if err := os.WriteFile(toolPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(toolPath, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidatePythonAggregationWindow(t *testing.T) {
	require.NoError(t, validatePythonAggregationWindow(10, 10))
	require.EqualError(
		t,
		validatePythonAggregationWindow(30, 10),
		"Python CPU profiler does not support continuous profiling: aggregation interval (10s) must equal duration (30s)",
	)
}

func TestPythonEmptyCompletionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, summary string
		ok            bool
	}{
		{"empty", "py-spy> Wrote raw flamegraph data. Samples: 0 Errors: 0", true},
		{"errors", "py-spy> Wrote raw flamegraph data. Samples: 0 Errors: 272", false},
		{"lost data", "py-spy> Wrote raw flamegraph data. Samples: 3 Errors: 0", false},
		{"missing", "", false},
		{"malformed", "py-spy> Wrote raw flamegraph data. Samples: 0 Errors: ?", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFakePySpy(t, "", 0)
			path := filepath.Join(dir, "py-spy")
			script, err := os.ReadFile(path)
			require.NoError(t, err)
			script = []byte(strings.ReplaceAll(string(script), "py-spy> Wrote raw flamegraph data. Samples: 0 Errors: 0", tc.summary))
			require.NoError(t, os.WriteFile(path, script, 0o600))
			p := &pythonCPUProfiler{duration: 1, freq: 99, toolPath: dir, pids: []int{123}}
			err = p.ReadDataLoop(t.Context(), func(any) { t.Fatal("empty output enqueued") })
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestPythonCancellationRemainsFailure(t *testing.T) {
	dir := writeFakePySpy(t, "", 0)
	path := filepath.Join(dir, "py-spy")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 10\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	p := &pythonCPUProfiler{duration: 1, freq: 99, toolPath: dir, pids: []int{123}}
	require.Error(t, p.ReadDataLoop(ctx, func(any) { t.Fatal("canceled output enqueued") }))
}

func TestPythonMixedPIDFailureRemainsFailure(t *testing.T) {
	dir := writeFakePySpy(t, "", 0)
	path := filepath.Join(dir, "py-spy")
	script, err := os.ReadFile(path)
	require.NoError(t, err)
	// The final argument is the target PID; fail one target only.
	script = []byte(strings.Replace(string(script), "set -eu", `set -eu
for arg do last=$arg; done
if [ "$last" = 456 ]; then echo denied >&2; exit 7; fi`, 1))
	require.NoError(t, os.WriteFile(path, script, 0o600))
	p := &pythonCPUProfiler{duration: 1, freq: 99, toolPath: dir, pids: []int{123, 456}}
	require.ErrorContains(t, p.ReadDataLoop(t.Context(), func(any) { t.Fatal("empty output enqueued") }), "PID[456]")
}

func TestEffectivePythonFreq(t *testing.T) {
	cases := []struct {
		name        string
		baseFreq    int
		explicit    bool
		targetProcs int
		availCores  float64
		want        int
	}{
		{"2C single process keeps default", 99, false, 1, 2, 99},
		{"2C two processes keeps default", 99, false, 2, 2, 99},
		{"2C four processes scales to 49", 99, false, 4, 2, 49},
		{"2C ten processes floors at 19", 99, false, 10, 2, 19},
		{"4C ten processes scales to 39", 99, false, 10, 4, 39},
		{"16C host ten processes keeps default", 99, false, 10, 16, 99},
		{"500m single process scales to 49", 99, false, 1, 0.5, 49},
		{"explicit freq is never scaled", 99, true, 10, 2, 99},
		{"already below floor stays as-is", 10, false, 10, 2, 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, effectivePythonFreq(tc.baseFreq, tc.explicit, tc.targetProcs, tc.availCores))
		})
	}
}

func TestParseCgroupCPUQuota(t *testing.T) {
	cores, ok := parseCgroupV2CPUMax("200000 100000")
	require.True(t, ok)
	require.InDelta(t, 2.0, cores, 0.001)

	_, ok = parseCgroupV2CPUMax("max 100000")
	require.False(t, ok)

	cores, ok = parseCgroupV1CPUQuota("200000", "100000")
	require.True(t, ok)
	require.InDelta(t, 2.0, cores, 0.001)

	_, ok = parseCgroupV1CPUQuota("-1", "100000")
	require.False(t, ok)
}

func TestAvailableCPUCoresFromNestedCgroupAncestors(t *testing.T) {
	root := t.TempDir()
	// Simulate host-mounted cgroup v2 where pod limit (2C) is on ancestor and huatuo child has "max".
	podDir := filepath.Join(root, "kubepods.slice", "pod123")
	childDir := filepath.Join(podDir, "huatuo-bamai")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(podDir, "cpu.max"), []byte("200000 100000\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("max 100000\n"), 0o600))

	v2Paths := &cgroups.ProcessPaths{Unified: "/kubepods.slice/pod123/huatuo-bamai"}
	require.InDelta(t, 2.0, availableCPUCoresFrom(v2Paths, root, 16), 0.001)

	// Tighter child quota (1C) wins over ancestor (2C).
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("100000 100000\n"), 0o600))
	require.InDelta(t, 1.0, availableCPUCoresFrom(v2Paths, root, 16), 0.001)

	// Quota exceeding host fallback is capped by fallback (min(best, fallback)).
	require.NoError(t, os.WriteFile(filepath.Join(podDir, "cpu.max"), []byte("3200000 100000\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("max 100000\n"), 0o600))
	require.InDelta(t, 8.0, availableCPUCoresFrom(v2Paths, root, 8), 0.001)

	// cgroup v1 nested cpu controller walk.
	v1Root := t.TempDir()
	v1Pod := filepath.Join(v1Root, "cpu", "kubepods", "burstable", "pod123")
	require.NoError(t, os.MkdirAll(v1Pod, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v1Pod, "cpu.cfs_quota_us"), []byte("200000\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(v1Pod, "cpu.cfs_period_us"), []byte("100000\n"), 0o600))
	v1Paths := &cgroups.ProcessPaths{
		Controllers: map[string]string{"cpu": "/kubepods/burstable/pod123"},
	}
	require.InDelta(t, 2.0, availableCPUCoresFrom(v1Paths, v1Root, 16), 0.001)

	// Unlimited hierarchy or nil ProcessPaths falls back to host CPU count.
	emptyRoot := t.TempDir()
	require.InDelta(t, 16.0, availableCPUCoresFrom(v2Paths, emptyRoot, 16), 0.001)
	require.InDelta(t, 16.0, availableCPUCoresFrom(nil, root, 16), 0.001)
}

func TestAvailableCPUCoresHonorsHostMountPrefix(t *testing.T) {
	hostPrefix := t.TempDir()
	podDir := filepath.Join(hostPrefix, "sys", "fs", "cgroup", "kubepods.slice", "pod456")
	childDir := filepath.Join(podDir, "huatuo-bamai")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(podDir, "cpu.max"), []byte("200000 100000\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "cpu.max"), []byte("max 100000\n"), 0o600))

	t.Setenv("HOST_MOUNT_PREFIX", hostPrefix)
	require.Equal(t, filepath.Join(hostPrefix, "sys", "fs", "cgroup"), cgrouppaths.Root())

	procPaths := &cgroups.ProcessPaths{Unified: "/kubepods.slice/pod456/huatuo-bamai"}
	require.InDelta(t, 2.0, availableCPUCoresFrom(procPaths, cgrouppaths.Root(), 16), 0.001)
}

func TestPythonWallClockSIGINTRetainsFlushedSamples(t *testing.T) {
	dir := writeFakePySpy(t, "", 0)
	path := filepath.Join(dir, "py-spy")
	script := `#!/bin/sh
set -eu
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
trap 'printf "foo (app.py:1) 5\n" > "$out"; echo "py-spy> Wrote raw flamegraph data. Samples: 5 Errors: 0"; exit 0' INT
echo "py-spy> 1.50s behind in sampling, results may be inaccurate. Try reducing the sampling rate"
sleep 30 &
wait $!
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))

	p := &pythonCPUProfiler{duration: 1, freq: 99, toolPath: dir, pids: []int{123}}
	var got []profiler.SampleOutput
	err := p.ReadDataLoop(t.Context(), func(v any) {
		got = append(got, v.(profiler.SampleOutput))
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Contains(t, got[0].Output, "foo (app.py:1) 5")
}

func TestPythonWallClockSIGKILLRejectsPartialSamplesWithoutSummary(t *testing.T) {
	origSlack := pySpyWallClockSlack
	origGrace := pySpyStopGracePeriod
	pySpyWallClockSlack = 100 * time.Millisecond
	pySpyStopGracePeriod = 200 * time.Millisecond
	t.Cleanup(func() {
		pySpyWallClockSlack = origSlack
		pySpyStopGracePeriod = origGrace
	})

	dir := writeFakePySpy(t, "", 0)
	path := filepath.Join(dir, "py-spy")
	// Ignore SIGINT and write partial data without emitting the completion summary,
	// forcing executil.Run to escalate to SIGKILL after pySpyStopGracePeriod.
	script := `#!/bin/sh
set -eu
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
trap '' INT
printf "partial (app.py:1) 5\n" > "$out"
echo "py-spy> 1.50s behind in sampling, results may be inaccurate. Try reducing the sampling rate"
sleep 30
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))

	p := &pythonCPUProfiler{duration: 1, freq: 99, toolPath: dir, pids: []int{123}}
	var got []profiler.SampleOutput
	err := p.ReadDataLoop(t.Context(), func(v any) {
		got = append(got, v.(profiler.SampleOutput))
	})
	require.Error(t, err)
	require.Empty(t, got)
}
