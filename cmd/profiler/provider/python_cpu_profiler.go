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
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/cgroups"
	cgrouppaths "github.com/ccfos/huatuo/internal/cgroups/paths"
	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/profiler"
	"github.com/ccfos/huatuo/internal/profiler/aggregator"
	pcontext "github.com/ccfos/huatuo/internal/profiler/context"
	profilerexec "github.com/ccfos/huatuo/internal/profiler/exec"
	profilerprocess "github.com/ccfos/huatuo/internal/profiler/process"
	"github.com/ccfos/huatuo/internal/profiler/registry"
	"github.com/ccfos/huatuo/internal/profiler/toolpath"
	"github.com/ccfos/huatuo/pkg/profiling"
)

type pythonCPUProfiler struct {
	duration        int
	freq            int
	effectiveFreq   atomic.Int64
	toolPath        string
	pids            []int
	wallClockSlack  time.Duration
	stopGracePeriod time.Duration
}

func init() {
	impl := &pythonCPUProfiler{}
	registry.Register(registry.ProfilerMeta{
		Type:           profiling.TypeCPU,
		Implementation: profiling.ImplementationPython,
		Description:    "Python CPU profiler using py-spy",
		Impl:           impl,
		NewAggregator:  impl.NewAggregator,
	})
}

// ManagesDuration marks py-spy as self-terminating after record --duration.
func (*pythonCPUProfiler) ManagesDuration() {}

func (p *pythonCPUProfiler) NewAggregator(pctx *pcontext.ProfilerContext) (aggregator.Aggregator, error) {
	aggr, err := newPythonCPUAggregator(pctx)
	if err != nil {
		return nil, err
	}
	aggr.sampleRateFn = p.effectiveFreq.Load
	return aggr, nil
}

const (
	minAdaptivePythonFreq       = 19
	defaultPySpyWallClockSlack  = 3 * time.Second
	defaultPySpyStopGracePeriod = 10 * time.Second
)

func effectivePythonFreq(baseFreq int, explicit bool, targetProcs int, availCores float64) int {
	if explicit || targetProcs <= 0 || baseFreq <= minAdaptivePythonFreq || availCores <= 0 {
		return baseFreq
	}
	scaled := int(float64(baseFreq) * availCores / float64(targetProcs))
	if scaled >= baseFreq {
		return baseFreq
	}
	if scaled < minAdaptivePythonFreq {
		return minAdaptivePythonFreq
	}
	return scaled
}

func availableCPUCores() float64 {
	fallback := float64(runtime.NumCPU())
	procPaths, err := cgroups.PathsForPID(os.Getpid())
	if err != nil {
		return fallback
	}
	return availableCPUCoresFrom(procPaths, cgrouppaths.Root(), fallback)
}

// availableCPUCoresFrom walks the current process's cgroup v2 and v1 cpu
// hierarchy from leaf to root and returns the tightest finite CPU quota,
// capped by fallback when fallback > 0.
func availableCPUCoresFrom(procPaths *cgroups.ProcessPaths, cgroupRoot string, fallback float64) float64 {
	if procPaths == nil {
		return fallback
	}
	v2Rel := procPaths.Unified
	v1Rel := procPaths.Controllers["cpu"]
	best := 0.0
	consider := func(cores float64, ok bool) {
		if ok && cores > 0 && (best == 0 || cores < best) {
			best = cores
		}
	}
	if v2Rel != "" {
		walkCgroupAncestors(cgroupRoot, v2Rel, func(dir string) {
			consider(parseCgroupV2CPUMax(readTrimmedFile(filepath.Join(dir, "cpu.max"))))
		})
	}
	if v1Rel != "" {
		for _, v1Mount := range []string{
			filepath.Join(cgroupRoot, "cpu"),
			filepath.Join(cgroupRoot, "cpu,cpuacct"),
		} {
			walkCgroupAncestors(v1Mount, v1Rel, func(dir string) {
				consider(parseCgroupV1CPUQuota(
					readTrimmedFile(filepath.Join(dir, "cpu.cfs_quota_us")),
					readTrimmedFile(filepath.Join(dir, "cpu.cfs_period_us")),
				))
			})
		}
	}
	if best > 0 {
		if fallback > 0 {
			return min(best, fallback)
		}
		return best
	}
	return fallback
}

func walkCgroupAncestors(mountRoot, rel string, visit func(dir string)) {
	rel = strings.TrimPrefix(filepath.Clean("/"+rel), "/")
	cur := mountRoot
	if rel != "" && rel != "." {
		cur = filepath.Join(mountRoot, rel)
	}
	rootClean := filepath.Clean(mountRoot)
	for {
		visit(cur)
		if filepath.Clean(cur) == rootClean {
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return
		}
		cur = parent
	}
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func parseCgroupV2CPUMax(raw string) (float64, bool) {
	fields := strings.Fields(raw)
	if len(fields) != 2 || fields[0] == "max" {
		return 0, false
	}
	quota, err1 := strconv.ParseInt(fields[0], 10, 64)
	period, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	return float64(quota) / float64(period), true
}

func parseCgroupV1CPUQuota(quotaRaw, periodRaw string) (float64, bool) {
	if quotaRaw == "" || periodRaw == "" {
		return 0, false
	}
	quota, err1 := strconv.ParseInt(quotaRaw, 10, 64)
	period, err2 := strconv.ParseInt(periodRaw, 10, 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	return float64(quota) / float64(period), true
}

func (p *pythonCPUProfiler) Start(pctx *pcontext.ProfilerContext) error {
	if err := toolpath.Validate(profiling.LanguagePython, pctx.ToolDir); err != nil {
		return err
	}
	if err := validatePythonAggregationWindow(pctx.Duration, pctx.AggrInterval); err != nil {
		return err
	}

	p.duration = pctx.Duration
	p.toolPath = pctx.ToolDir

	pids, totalProcs, err := resolvePythonPids(pctx)
	if err != nil {
		return err
	}
	if err := validateResolvedPIDs("Python", pids); err != nil {
		return err
	}
	if len(pctx.PIDs) > 0 {
		if err := validateProcessExecutables("Python", "python", pids); err != nil {
			return err
		}
		if err := validateExpectedExecPath(pids, pctx.ExecPath); err != nil {
			return err
		}
	}
	pids, err = pythonRootPids(pids, process.PPID)
	if err != nil {
		return err
	}
	if err := validateMaxProfilerProcesses("Python", pids, pctx.MaxProfilerProcesses); err != nil {
		return err
	}

	availCores := availableCPUCores()
	effectiveFreq := effectivePythonFreq(pctx.Freq, pctx.FreqExplicit, totalProcs, availCores)
	if effectiveFreq != pctx.Freq {
		log.Infof("python cpu profiler: scaled default freq from %dHz to %dHz for %d target processes (availCores=%.2f)", pctx.Freq, effectiveFreq, totalProcs, availCores)
	}
	p.freq = effectiveFreq
	p.effectiveFreq.Store(int64(effectiveFreq))
	p.pids = pids

	return nil
}

func (p *pythonCPUProfiler) ReadDataLoop(ctx context.Context, enqueue func(any)) error {
	cmdResults := runPySpy(ctx, p.pids, p.duration, p.freq, p.toolPath, p.wallClockSlack, p.stopGracePeriod)

	var errorMessages []string

	for i := range cmdResults {
		cmdRes := cmdResults[i]
		targetPid := cmdRes.PID

		if !cmdRes.Succeeded() {
			errorMessages = append(errorMessages,
				fmt.Sprintf(
					"PID[%d] sampling failed: %v, diagnostics: %q",
					targetPid,
					cmdRes.Err,
					string(cmdRes.Diagnostics),
				))

			continue
		}

		if len(bytes.TrimSpace(cmdRes.Output)) == 0 {
			// py-spy may exit zero after failed stack reads. Only an explicit
			// zero-sample, zero-error summary establishes a successful empty run.
			if !pythonEmptySuccess(cmdRes.Diagnostics) {
				errorMessages = append(errorMessages,
					fmt.Sprintf("PID[%d] sampling failed: empty result without a zero-error completion summary, diagnostics: %q", targetPid, cmdRes.Diagnostics))
			}
			continue
		}
		if !validPythonSamples(string(cmdRes.Output)) {
			errorMessages = append(errorMessages, fmt.Sprintf("PID[%d] sampling failed: malformed sample output", targetPid))
			continue
		}
		enqueue(profiler.SampleOutput{
			PID:    targetPid,
			Output: string(cmdRes.Output),
		})
	}

	if len(errorMessages) > 0 {
		return fmt.Errorf("sampling failed:\n%s", strings.Join(errorMessages, "\n"))
	}

	return nil
}

func (p *pythonCPUProfiler) Stop(_ *pcontext.ProfilerContext) error {
	return nil
}

func resolvePythonPids(pctx *pcontext.ProfilerContext) ([]int, int, error) {
	if len(pctx.PIDs) > 0 {
		return pctx.PIDs, len(pctx.PIDs), nil
	}

	pids, totalProcs, err := profilerprocess.ContainerRootPIDsWithCount(pctx.ContainerID, profilerprocess.ExecutableFilter{
		ExecutablePrefix: "python",
		ExecutablePath:   pctx.ExecPath,
	})
	if err != nil {
		return nil, 0, err
	}

	if len(pids) == 0 {
		return nil, 0, fmt.Errorf("sampling failed: no target Python processes found in container %q", pctx.ContainerID)
	}

	return pids, totalProcs, nil
}

func runPySpy(
	ctx context.Context,
	pids []int,
	dur int,
	freq int,
	pyspyPath string,
	wallClockSlack time.Duration,
	stopGracePeriod time.Duration,
) []*profilerexec.Result {
	wallClockSlack = cmp.Or(wallClockSlack, defaultPySpyWallClockSlack)
	stopGracePeriod = cmp.Or(stopGracePeriod, defaultPySpyStopGracePeriod)
	pyspyBin := filepath.Join(pyspyPath, "py-spy")
	durStr := strconv.Itoa(dur)
	freqStr := strconv.Itoa(freq)

	// Capture bounded status output separately for each PID. Unlike the generic
	// memfd runner, Python needs stdout's completion summary to validate emptiness.
	results := make([]*profilerexec.Result, len(pids))
	var wg sync.WaitGroup
	for i, pid := range pids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runCtx := ctx
			var cancel context.CancelFunc
			if dur > 0 {
				runCtx, cancel = context.WithTimeout(ctx, time.Duration(dur)*time.Second+wallClockSlack)
				defer cancel()
			}
			result := &profilerexec.Result{PID: pid, Command: pyspyBin}
			output, err := executil.Run(runCtx, executil.Spec{
				Path:            pyspyBin,
				StopSignal:      syscall.SIGINT,
				StopGracePeriod: stopGracePeriod,
				MaxStdoutBytes:  4096,
				MaxStderrBytes:  4096,
			},
				executil.WithMemfdOutput(16<<20, func(outputPath string) []string {
					return buildPySpyArgs(pid, durStr, freqStr, outputPath)
				}))
			result.Diagnostics = append(append(output.Stdout, '\n'), output.Stderr...)
			if bytes.Contains(result.Diagnostics, []byte("behind in sampling")) {
				log.Warnf("python cpu profiler: py-spy PID[%d] fell behind in sampling (freq=%dHz, duration=%ds)", pid, freq, dur)
			}
			// py-spy exits on sample count (duration * rate), not wall-clock time.
			// When CPU-throttled, SIGINT at the wall-clock deadline lets py-spy flush
			// collected samples and exit cleanly instead of stretching past callers' timeouts.
			// Only retain samples when py-spy emitted its completion summary (establishing
			// a clean SIGINT flush rather than a SIGKILL truncation with partial memfd data).
			hasFlushedSamples := len(bytes.TrimSpace(output.Memfd)) > 0 && pythonHasCompletion(result.Diagnostics)
			if errors.Is(err, executil.ErrRunTimeout) && ctx.Err() == nil &&
				(hasFlushedSamples || pythonEmptySuccess(result.Diagnostics)) {
				log.Warnf("python cpu profiler: py-spy PID[%d] reached wall-clock limit (%ds), kept flushed samples via SIGINT", pid, dur)
				err = nil
			}
			result.Err = err
			if err == nil {
				result.Output = output.Memfd
			}
			results[i] = result
		}()
	}
	wg.Wait()
	return results
}

func buildPySpyArgs(pid int, duration, frequency, outputPath string) []string {
	return []string{
		"record",
		"-d", duration,
		"-f", "raw",
		"-r", frequency,
		"--subprocesses",
		"-o", outputPath,
		"-p", strconv.Itoa(pid),
	}
}

var pythonCompletion = regexp.MustCompile(`(?m)^py-spy> Wrote raw flamegraph data[^\r\n]* Samples: ([0-9]+) Errors: ([0-9]+)\r?$`)

func pythonHasCompletion(diagnostics []byte) bool {
	return len(pythonCompletion.FindAllSubmatch(diagnostics, -1)) == 1
}

func pythonEmptySuccess(diagnostics []byte) bool {
	summaries := pythonCompletion.FindAllSubmatch(diagnostics, -1)
	return len(summaries) == 1 && string(summaries[0][1]) == "0" && string(summaries[0][2]) == "0"
}

func validPythonSamples(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		_, count, ok := parseCollapsedLine(line)
		if !ok || count <= 0 {
			return false
		}
	}
	return true
}
