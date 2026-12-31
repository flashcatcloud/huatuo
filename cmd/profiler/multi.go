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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ccfos/huatuo/cmd/profiler/provider"
	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiler/aggregator"
	pcontext "github.com/ccfos/huatuo/internal/profiler/context"
	"github.com/ccfos/huatuo/internal/profiler/output"
	"github.com/ccfos/huatuo/internal/profiler/registry"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/profiling"

	"github.com/cilium/ebpf"
	"github.com/urfave/cli/v2"
)

type multiSpec struct {
	ProfileType string
	TracerID    string
	Type        profiling.Type
	Mode        profiling.Mode
	OffCPUPhase profiling.OffCPUPhase
}

type multiSpecResult struct {
	ProfileType string `json:"profile_type"`
	TracerID    string `json:"tracer_id"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

type multiResultFile struct {
	Results []multiSpecResult `json:"results"`
}

type multiRunSpec struct {
	index    int
	spec     multiSpec
	pctx     *pcontext.ProfilerContext
	pipe     *aggregator.Pipeline
	tsClient *toolstream.Client
}

type multiRunUnit struct {
	profiler registry.Profiler
	startCtx *pcontext.ProfilerContext
	specs    []multiRunSpec
}

func isNativeLanguage(lang profiling.Language) bool {
	return lang == profiling.LanguageGo || lang == profiling.LanguageC || lang == profiling.LanguageCPP
}

func parseNativeProfileType(profileType string) (profiling.Type, profiling.Mode, profiling.OffCPUPhase, error) {
	switch profileType {
	case "cpu":
		return profiling.TypeCPU, profiling.ModeOnCPU, "", nil
	case "offcpu:blocked":
		return profiling.TypeCPU, profiling.ModeOffCPU, profiling.OffCPUPhaseBlocked, nil
	case "offcpu:runqueue":
		return profiling.TypeCPU, profiling.ModeOffCPU, profiling.OffCPUPhaseRunqueue, nil
	case "offcpu:all":
		return profiling.TypeCPU, profiling.ModeOffCPU, profiling.OffCPUPhaseAll, nil
	case "memory:physical_alloc":
		return profiling.TypeMemory, profiling.ModePhysicalAlloc, "", nil
	case "memory:physical_usage":
		return profiling.TypeMemory, profiling.ModePhysicalUsage, "", nil
	case "memory:virtual_alloc":
		return profiling.TypeMemory, profiling.ModeVirtualAlloc, "", nil
	default:
		return "", "", "", fmt.Errorf("unsupported native profile type %q", profileType)
	}
}

func parseMultiSpecs(rawSpecs []string) ([]multiSpec, error) {
	if len(rawSpecs) == 0 {
		return nil, errors.New("at least one --spec is required")
	}
	specs := make([]multiSpec, 0, len(rawSpecs))
	seenTracers := make(map[string]struct{}, len(rawSpecs))
	seenTypes := make(map[string]struct{}, len(rawSpecs))

	for _, raw := range rawSpecs {
		profileType, tracerID, ok := strings.Cut(raw, "=")
		if !ok || profileType == "" || tracerID == "" {
			return nil, fmt.Errorf("invalid --spec %q: expected <profileType>=<tracerID>", raw)
		}
		typ, mode, phase, err := parseNativeProfileType(profileType)
		if err != nil {
			return nil, err
		}
		if _, dup := seenTracers[tracerID]; dup {
			return nil, fmt.Errorf("duplicate tracer ID %q in --spec", tracerID)
		}
		if _, dup := seenTypes[profileType]; dup {
			return nil, fmt.Errorf("duplicate profile type %q in --spec", profileType)
		}
		seenTracers[tracerID] = struct{}{}
		seenTypes[profileType] = struct{}{}
		specs = append(specs, multiSpec{
			ProfileType: profileType,
			TracerID:    tracerID,
			Type:        typ,
			Mode:        mode,
			OffCPUPhase: phase,
		})
	}
	return specs, nil
}

func validateMultiSpecCLI(ctx *cli.Context) error {
	for _, conflict := range []string{"type", "tracer-id", "cpu-mode", "memory-mode", "offcpu-phase"} {
		if ctx.IsSet(conflict) {
			return fmt.Errorf("--%s cannot be used together with --spec", conflict)
		}
	}
	if ctx.String("language") == "" {
		return errors.New("missing required flag: --language")
	}
	lang, err := profiling.ParseLanguage(ctx.String("language"))
	if err != nil {
		return err
	}
	if !isNativeLanguage(lang) {
		return fmt.Errorf("--spec multi-metric profiling is supported only for native languages (go, c, c++), got %q", lang)
	}
	specs, err := parseMultiSpecs(ctx.StringSlice("spec"))
	if err != nil {
		return err
	}

	var hasOnCPU, hasOffCPU, hasMemory, hasPhysicalMem bool
	for _, s := range specs {
		switch {
		case s.Type == profiling.TypeCPU && s.Mode == profiling.ModeOnCPU:
			hasOnCPU = true
		case s.Type == profiling.TypeCPU && s.Mode == profiling.ModeOffCPU:
			hasOffCPU = true
		case s.Type == profiling.TypeMemory:
			hasMemory = true
			if s.Mode != profiling.ModeVirtualAlloc {
				hasPhysicalMem = true
			}
		}
	}

	if err := validateSinglePID(ctx, "native"); err != nil {
		return err
	}
	if hasMemory {
		if err := validateExactlyOneTarget(ctx); err != nil {
			return err
		}
	}
	if ctx.IsSet("freq") {
		if !hasOnCPU {
			return errors.New("--freq requires an on-CPU (cpu) spec")
		}
		if ctx.Int("freq") < 1 {
			return errors.New("frequency must be at least 1 sample per second")
		}
	}
	if ctx.Bool("require-hardware-pmu") && !hasOnCPU {
		return errors.New("--require-hardware-pmu requires an on-CPU (cpu) spec")
	}
	if ctx.IsSet("offcpu-min-duration-us") && !hasOffCPU {
		return errors.New("--offcpu-min-duration-us requires an off-CPU spec")
	}
	if ctx.Bool("offcpu-stats") && !hasOffCPU {
		return errors.New("--offcpu-stats requires an off-CPU spec")
	}
	if ctx.String("output-format") != "remote" {
		return errors.New("--spec multi-metric profiling requires --output-format=remote")
	}
	if ctx.String("cpuid") != "" && !hasOnCPU && !hasOffCPU {
		return errors.New("--cpuid requires an on-CPU or off-CPU spec")
	}
	if ctx.String("binary-match-path") != "" {
		return errors.New("--binary-match-path is not supported by native profilers")
	}
	if ctx.IsSet("physical-memory-probability") {
		if !hasPhysicalMem {
			return errors.New("--physical-memory-probability requires a native physical memory spec")
		}
		prob := ctx.Uint("physical-memory-probability")
		if prob < 1 || prob > 100 {
			return errors.New("physical memory probability must be between 1 and 100")
		}
	}
	return validateCommonOptions(ctx)
}

func runMultiNativeAction(cliCtx *cli.Context, signalLog *bytes.Buffer) error {
	specs, err := parseMultiSpecs(cliCtx.StringSlice("spec"))
	if err != nil {
		return err
	}
	resultFile := cliCtx.String("result-file")

	cleanupBPF, err := initBpfManager(cliCtx.Int("duration"))
	if err != nil {
		return err
	}
	defer cleanupBPF()

	basePctx, err := pcontext.NewMultiBaseProfilerContext(cliCtx, signalLog)
	if err != nil {
		return err
	}
	defer basePctx.Cancel()

	if cliCtx.Bool("enable-pprof") {
		server, err := startPprofServer(basePctx.Ctx, profilerPprofAddress)
		if err != nil {
			return err
		}
		defer func() {
			if err := server.Close(); err != nil {
				log.Errorf("close pprof server on %s: %v", profilerPprofAddress, err)
			}
		}()
		log.Infof("pprof server started on %s", profilerPprofAddress)
	}

	stackA, stackB, err := bpf.NewSharedStackMaps()
	if err != nil {
		return fmt.Errorf("create shared stack maps: %w", err)
	}
	sharedStackMaps := map[string]*ebpf.Map{
		"stack_map_a": stackA,
		"stack_map_b": stackB,
	}
	sharedUsym := symbol.NewUsymResolver()
	closeShared := func() {
		sharedUsym.Close()
		if err := stackA.Close(); err != nil {
			log.Warnf("close shared stack_map_a: %v", err)
		}
		if err := stackB.Close(); err != nil {
			log.Warnf("close shared stack_map_b: %v", err)
		}
	}

	// Build per-spec contexts, toolstream clients, aggregators, and pipelines.
	sockPath := cliCtx.String("output-storage")
	buildRunSpec := func(idx int, s multiSpec) (multiRunSpec, error) {
		pctx := *basePctx
		pctx.Type = s.Type
		pctx.Mode = s.Mode
		pctx.OffCPUPhase = s.OffCPUPhase
		pctx.TracerID = s.TracerID
		pctx.IsOneShotAgg = false

		var tsClient *toolstream.Client
		if pctx.OutputFormat == output.FormatRemote {
			var connErr error
			tsClient, connErr = pcontext.NewToolstreamClient(sockPath, s.TracerID)
			if connErr != nil {
				return multiRunSpec{}, connErr
			}
			pctx.ToolstreamClient = tsClient
		}

		meta, err := registry.Get(profiling.ImplementationNative, s.Type)
		if err != nil {
			if tsClient != nil {
				_ = tsClient.Close()
			}
			return multiRunSpec{}, err
		}
		aggr, err := meta.NewAggregator(&pctx)
		if err != nil {
			if tsClient != nil {
				_ = tsClient.Close()
			}
			return multiRunSpec{}, fmt.Errorf("create aggregator for %s: %w", s.ProfileType, err)
		}
		pipe := aggregator.NewPipeline(&pctx, aggr)
		return multiRunSpec{
			index:    idx,
			spec:     s,
			pctx:     &pctx,
			pipe:     pipe,
			tsClient: tsClient,
		}, nil
	}

	var (
		units         []*multiRunUnit
		offCPUIndices []int
		preFailed     = make(map[int]multiSpecResult)
	)
	for i, s := range specs {
		if s.Type == profiling.TypeCPU && s.Mode == profiling.ModeOffCPU {
			offCPUIndices = append(offCPUIndices, i)
		}
	}

	// Group 2+ off-CPU specs onto a single native_offcpu_profiler.o load.
	mergedOffCPU := len(offCPUIndices) >= 2
	if mergedOffCPU {
		var offCPUSpecs []multiRunSpec
		var offCPUCtxs []*pcontext.ProfilerContext
		for _, idx := range offCPUIndices {
			rs, buildErr := buildRunSpec(idx, specs[idx])
			if buildErr != nil {
				preFailed[idx] = multiSpecResult{
					ProfileType: specs[idx].ProfileType,
					TracerID:    specs[idx].TracerID,
					Status:      "failed",
					Error:       buildErr.Error(),
				}
				continue
			}
			offCPUSpecs = append(offCPUSpecs, rs)
			offCPUCtxs = append(offCPUCtxs, rs.pctx)
		}
		if len(offCPUSpecs) > 0 {
			if err := provider.ValidateMergedOffCPUContexts(offCPUCtxs); err != nil {
				for _, rs := range offCPUSpecs {
					if rs.tsClient != nil {
						_ = rs.tsClient.Close()
					}
					preFailed[rs.index] = multiSpecResult{
						ProfileType: rs.spec.ProfileType,
						TracerID:    rs.spec.TracerID,
						Status:      "failed",
						Error:       err.Error(),
					}
				}
			} else {
				meta, err := registry.Get(profiling.ImplementationNative, profiling.TypeCPU)
				if err != nil {
					for _, rs := range offCPUSpecs {
						if rs.tsClient != nil {
							_ = rs.tsClient.Close()
						}
						preFailed[rs.index] = multiSpecResult{
							ProfileType: rs.spec.ProfileType,
							TracerID:    rs.spec.TracerID,
							Status:      "failed",
							Error:       err.Error(),
						}
					}
				} else {
					prof := meta.NewProfiler()
					provider.ConfigureSharedNativeResources(prof, sharedStackMaps, sharedUsym)
					if len(offCPUSpecs) >= 2 {
						routes := make([]provider.OffCPURoute, len(offCPUSpecs))
						for i, rs := range offCPUSpecs {
							routes[i] = provider.OffCPURoute{
								Phase:   rs.spec.OffCPUPhase,
								Enqueue: rs.pipe.Enqueue,
							}
						}
						if err := provider.ConfigureMergedOffCPU(prof, routes); err != nil {
							for _, rs := range offCPUSpecs {
								if rs.tsClient != nil {
									_ = rs.tsClient.Close()
								}
								preFailed[rs.index] = multiSpecResult{
									ProfileType: rs.spec.ProfileType,
									TracerID:    rs.spec.TracerID,
									Status:      "failed",
									Error:       err.Error(),
								}
							}
						} else {
							startCtx := *offCPUSpecs[0].pctx
							startCtx.OffCPUPhase = profiling.OffCPUPhaseAll
							units = append(units, &multiRunUnit{
								profiler: prof,
								startCtx: &startCtx,
								specs:    offCPUSpecs,
							})
						}
					} else {
						units = append(units, &multiRunUnit{
							profiler: prof,
							startCtx: offCPUSpecs[0].pctx,
							specs:    offCPUSpecs,
						})
					}
				}
			}
		}
	}

	for i, s := range specs {
		if mergedOffCPU && s.Type == profiling.TypeCPU && s.Mode == profiling.ModeOffCPU {
			continue
		}
		rs, buildErr := buildRunSpec(i, s)
		if buildErr != nil {
			preFailed[i] = multiSpecResult{
				ProfileType: s.ProfileType,
				TracerID:    s.TracerID,
				Status:      "failed",
				Error:       buildErr.Error(),
			}
			continue
		}
		meta, err := registry.Get(profiling.ImplementationNative, s.Type)
		if err != nil {
			if rs.tsClient != nil {
				_ = rs.tsClient.Close()
			}
			preFailed[i] = multiSpecResult{
				ProfileType: s.ProfileType,
				TracerID:    s.TracerID,
				Status:      "failed",
				Error:       err.Error(),
			}
			continue
		}
		prof := meta.NewProfiler()
		provider.ConfigureSharedNativeResources(prof, sharedStackMaps, sharedUsym)
		units = append(units, &multiRunUnit{
			profiler: prof,
			startCtx: rs.pctx,
			specs:    []multiRunSpec{rs},
		})
	}

	return executeMultiUnitsWithPreFailed(
		basePctx.Ctx,
		basePctx.Cancel,
		basePctx.Duration,
		len(specs),
		units,
		preFailed,
		resultFile,
		closeShared,
	)
}

func executeMultiUnits(
	ctx context.Context,
	cancel context.CancelFunc,
	durationSec int,
	totalSpecs int,
	units []*multiRunUnit,
	resultFile string,
	closeShared func(),
) error {
	return executeMultiUnitsWithPreFailed(ctx, cancel, durationSec, totalSpecs, units, nil, resultFile, closeShared)
}

func executeMultiUnitsWithPreFailed(
	ctx context.Context,
	cancel context.CancelFunc,
	durationSec int,
	totalSpecs int,
	units []*multiRunUnit,
	preFailed map[int]multiSpecResult,
	resultFile string,
	closeShared func(),
) error {
	if closeShared != nil {
		defer closeShared()
	}

	results := make([]multiSpecResult, totalSpecs)
	for idx, r := range preFailed {
		if idx >= 0 && idx < len(results) {
			results[idx] = r
		}
	}

	type startedUnit struct {
		unit    *multiRunUnit
		loopErr error
	}
	started := make([]*startedUnit, 0, len(units))
	var loopWG sync.WaitGroup

	for _, unit := range units {
		for _, rs := range unit.specs {
			rs.pipe.Start()
		}
		if err := unit.profiler.Start(unit.startCtx); err != nil {
			log.Errorf("multi-native start failed: %v", err)
			for _, rs := range unit.specs {
				rs.pipe.Stop()
				if rs.tsClient != nil {
					_ = rs.tsClient.Close()
				}
				results[rs.index] = multiSpecResult{
					ProfileType: rs.spec.ProfileType,
					TracerID:    rs.spec.TracerID,
					Status:      "failed",
					Error:       fmt.Sprintf("start profiler: %v", err),
				}
			}
			continue
		}
		su := &startedUnit{unit: unit}
		started = append(started, su)
		// Start draining each unit's ring buffer immediately after its BPF
		// program attaches so early-started probes do not drop events while
		// subsequent units load.
		loopWG.Add(1)
		go func(su *startedUnit) {
			defer loopWG.Done()
			var enqueue func(any)
			if len(su.unit.specs) == 1 {
				enqueue = su.unit.specs[0].pipe.Enqueue
			} else {
				// Merged off-CPU routes directly to each spec's pipeline inside ReadDataLoop.
				enqueue = func(any) {}
			}
			su.loopErr = su.unit.profiler.ReadDataLoop(ctx, enqueue)
		}(su)
	}

	if len(started) == 0 {
		if err := writeMultiResultFile(resultFile, results); err != nil {
			log.Errorf("write multi result file: %v", err)
		}
		return combineMultiSpecErrors(results)
	}

	allLoopsDone := make(chan struct{})
	go func() {
		loopWG.Wait()
		close(allLoopsDone)
	}()

	// Native integration tests use this exact message as the barrier before
	// releasing target workloads.
	log.Info("data reading loop started")

	var deadline <-chan time.Time
	if durationSec > 0 {
		t := time.NewTimer(time.Duration(durationSec) * time.Second)
		defer t.Stop()
		deadline = t.C
	}

	var ctxErr error
	select {
	case <-deadline:
		log.Info("multi-native profiler auto-stop by duration")
	case <-ctx.Done():
		ctxErr = ctx.Err()
		log.Infof("multi-native profiler stop by context: %v", ctxErr)
	case <-allLoopsDone:
		log.Info("multi-native profiler stop by all loops exiting")
	}

	cancel()
	<-allLoopsDone
	log.Info("data reading loop ended")

	for _, su := range started {
		if stopErr := su.unit.profiler.Stop(su.unit.startCtx); stopErr != nil {
			log.Errorf("multi-native profiler stop: %v", stopErr)
		}
	}

	for _, su := range started {
		for _, rs := range su.unit.specs {
			rs.pipe.Stop()

			var specErr error
			if ctxErr != nil {
				specErr = ctxErr
			}
			if su.loopErr != nil {
				specErr = errors.Join(specErr, su.loopErr)
			}
			if rs.pipe.HasExportError() {
				specErr = errors.Join(specErr, errors.New("pipeline export failed"))
			}

			if rs.tsClient != nil {
				if specErr == nil {
					if endErr := rs.tsClient.End(); endErr != nil {
						specErr = fmt.Errorf("close toolstream: %w", endErr)
					}
				} else {
					_ = rs.tsClient.Close()
				}
			}

			if specErr != nil {
				results[rs.index] = multiSpecResult{
					ProfileType: rs.spec.ProfileType,
					TracerID:    rs.spec.TracerID,
					Status:      "failed",
					Error:       specErr.Error(),
				}
			} else {
				results[rs.index] = multiSpecResult{
					ProfileType: rs.spec.ProfileType,
					TracerID:    rs.spec.TracerID,
					Status:      "completed",
				}
			}
		}
	}

	if err := writeMultiResultFile(resultFile, results); err != nil {
		log.Errorf("write multi result file: %v", err)
	}

	if ctxErr != nil {
		return ctxErr
	}

	for _, r := range results {
		if r.Status == "completed" {
			return nil
		}
	}
	return combineMultiSpecErrors(results)
}

func writeMultiResultFile(path string, results []multiSpecResult) error {
	if path == "" {
		return nil
	}
	payload, err := json.Marshal(multiResultFile{Results: results})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".huatuo-multi-result-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func combineMultiSpecErrors(results []multiSpecResult) error {
	errs := make([]error, 0, len(results))
	for _, r := range results {
		if r.Status != "completed" {
			msg := r.Error
			if msg == "" {
				msg = "failed"
			}
			errs = append(errs, fmt.Errorf("%s (%s): %s", r.ProfileType, r.TracerID, msg))
		}
	}
	if len(errs) == 0 {
		return errors.New("all multi-native profiling specs failed")
	}
	return errors.Join(errs...)
}
