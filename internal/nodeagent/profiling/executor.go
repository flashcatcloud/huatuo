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
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	multiSpecAwaitGrace = 10 * time.Second
	maxResultFileBytes  = 1 << 20 // 1 MiB
	maxMetricErrorBytes = 256
)

var metricErrorURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// SanitizeMetricError normalizes whitespace, redacts URLs, and bounds a
// per-metric error string so API responses remain concise and do not leak
// internal endpoints or unbounded payloads.
func SanitizeMetricError(raw string) string {
	if raw == "" {
		return ""
	}
	cleaned := strings.Join(strings.Fields(raw), " ")
	cleaned = metricErrorURLPattern.ReplaceAllString(cleaned, "[redacted-url]")
	if len(cleaned) <= maxMetricErrorBytes {
		return cleaned
	}
	limit := maxMetricErrorBytes - 3
	for limit > 0 && !utf8.RuneStart(cleaned[limit]) {
		limit--
	}
	return strings.TrimRight(cleaned[:limit], " ") + "..."
}

func sanitizePublishError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "publish failed: " + context.DeadlineExceeded.Error()
	}
	if errors.Is(err, context.Canceled) {
		return "publish failed: " + context.Canceled.Error()
	}
	return "publish failed: storage backend error"
}

func sanitizeAwaitError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "await stream failed: " + context.DeadlineExceeded.Error()
	}
	if errors.Is(err, context.Canceled) {
		return "await stream failed: " + context.Canceled.Error()
	}
	return "await stream failed"
}

type executor struct {
	process    *executil.Process
	stream     *toolstream.Server
	publisher  ResultPublisher
	requestID  string
	specs      []MetricSpec
	resultDir  string
	resultFile string
	onStart    func()
	onResults  func([]MetricResult)
}

func newExecutor(
	process *executil.Process,
	stream *toolstream.Server,
	publisher ResultPublisher,
	requestID string,
) *executor {
	return &executor{
		process:   process,
		stream:    stream,
		publisher: publisher,
		requestID: requestID,
	}
}

func newMultiExecutor(
	process *executil.Process,
	stream *toolstream.Server,
	publisher ResultPublisher,
	requestID string,
	specs []MetricSpec,
	resultDir string,
	resultFile string,
	onResults func([]MetricResult),
) *executor {
	return &executor{
		process:    process,
		stream:     stream,
		publisher:  publisher,
		requestID:  requestID,
		specs:      slices.Clone(specs),
		resultDir:  resultDir,
		resultFile: resultFile,
		onResults:  onResults,
	}
}

func (e *executor) cleanupResultPath() {
	if e.resultDir != "" {
		_ = os.RemoveAll(e.resultDir)
		return
	}
	if e.resultFile != "" {
		_ = os.Remove(e.resultFile)
	}
}

func (e *executor) Start(ctx context.Context) error {
	if e.onStart != nil {
		e.onStart()
	}
	if len(e.specs) > 0 {
		return e.startMulti(ctx)
	}
	if err := e.stream.ExpectSession(types.ProfilingToolName, e.requestID); err != nil {
		return fmt.Errorf("expect profiler result stream: %w", errors.Join(err, e.process.Close()))
	}
	if err := e.process.Start(ctx); err != nil {
		e.stream.CancelSession(types.ProfilingToolName, e.requestID)
		closeErr := e.process.Close()
		if !errors.Is(err, executil.ErrProcessAlreadyStarted) {
			select {
			case <-e.process.Done():
				err = e.process.Wait()
			default:
			}
		}
		return e.withOutput("start profiler", errors.Join(err, closeErr))
	}
	return nil
}

func (e *executor) startMulti(ctx context.Context) error {
	registered := make([]string, 0, len(e.specs))
	for _, spec := range e.specs {
		if err := e.stream.ExpectSession(types.ProfilingToolName, spec.TracerID); err != nil {
			for _, id := range registered {
				e.stream.CancelSession(types.ProfilingToolName, id)
			}
			e.cleanupResultPath()
			return fmt.Errorf("expect profiler result stream %s: %w", spec.TracerID, errors.Join(err, e.process.Close()))
		}
		registered = append(registered, spec.TracerID)
	}
	if err := e.process.Start(ctx); err != nil {
		for _, id := range registered {
			e.stream.CancelSession(types.ProfilingToolName, id)
		}
		e.cleanupResultPath()
		closeErr := e.process.Close()
		if !errors.Is(err, executil.ErrProcessAlreadyStarted) {
			select {
			case <-e.process.Done():
				err = e.process.Wait()
			default:
			}
		}
		return e.withOutput("start profiler", errors.Join(err, closeErr))
	}
	return nil
}

func (e *executor) Wait() error {
	err := e.process.Wait()
	if err == executil.ErrStopped { //nolint:errorlint // Wrapped or joined stop markers can contain independent failures.
		err = errors.Join(operation.ErrStopped, err)
	}
	return e.withOutput("wait for profiler", err)
}

func (e *executor) Stop(ctx context.Context) error {
	return e.withOutput("stop profiler", e.process.Stop(ctx))
}

func (e *executor) Finalize(ctx context.Context, mode operation.FinalizeMode) (err error) {
	defer func() {
		err = errors.Join(err, e.process.Close())
	}()

	if err := ctx.Err(); err != nil {
		if len(e.specs) > 0 {
			for _, spec := range e.specs {
				e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
			}
			e.cleanupResultPath()
		}
		return fmt.Errorf("finalize profiler: %w", err)
	}
	if len(e.specs) > 0 {
		return e.finalizeMulti(ctx, mode)
	}
	switch mode {
	case operation.FinalizePublish:
		if err := e.stream.AwaitSession(ctx, types.ProfilingToolName, e.requestID); err != nil {
			return fmt.Errorf("finalize profiler result stream: %w", err)
		}
		if err := e.publisher.Publish(ctx, e.requestID); err != nil {
			return fmt.Errorf("finalize profiler publication: %w", err)
		}
		return nil
	case operation.FinalizeDiscard:
		e.stream.CancelSession(types.ProfilingToolName, e.requestID)
		return nil
	default:
		return fmt.Errorf("finalize profiler: unsupported mode %d", mode)
	}
}

func (e *executor) readAndRemoveResultFile() map[string]MetricResult {
	if e.resultFile == "" {
		e.cleanupResultPath()
		return nil
	}
	defer e.cleanupResultPath()

	f, err := os.Open(e.resultFile)
	if err != nil {
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxResultFileBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxResultFileBytes+1))
	if err != nil || len(data) > maxResultFileBytes {
		return nil
	}

	var parsed struct {
		Results []MetricResult `json:"results"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	byTracer := make(map[string]MetricResult, len(parsed.Results))
	for _, r := range parsed.Results {
		if r.TracerID != "" {
			byTracer[r.TracerID] = r
		}
	}
	return byTracer
}

func (e *executor) finalizeMulti(ctx context.Context, mode operation.FinalizeMode) error {
	fileResults := e.readAndRemoveResultFile()

	switch mode {
	case operation.FinalizeDiscard:
		results := make([]MetricResult, len(e.specs))
		for i, spec := range e.specs {
			e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
			errMsg := "profiling aborted"
			if fr, ok := fileResults[spec.TracerID]; ok && fr.Status == "failed" && fr.Error != "" {
				if sanitized := SanitizeMetricError(fr.Error); sanitized != "" {
					errMsg = sanitized
				}
			}
			results[i] = MetricResult{
				ProfileType: spec.ProfileType,
				TracerID:    spec.TracerID,
				Status:      "failed",
				Error:       errMsg,
			}
		}
		if e.onResults != nil {
			e.onResults(results)
		}
		return nil

	case operation.FinalizePublish:
		results := make([]MetricResult, len(e.specs))
		var (
			pending    []int
			failedErrs []error
		)
		for i, spec := range e.specs {
			if fr, ok := fileResults[spec.TracerID]; ok && fr.Status == "failed" {
				e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
				msg := SanitizeMetricError(fr.Error)
				if fr.Error != msg {
					log.Warnf("multi-spec profiler failed for %s (%s): %s", spec.ProfileType, spec.TracerID, fr.Error)
				}
				results[i] = MetricResult{
					ProfileType: spec.ProfileType,
					TracerID:    spec.TracerID,
					Status:      "failed",
					Error:       msg,
				}
				failedErrs = append(failedErrs, fmt.Errorf("%s (%s): %s", spec.ProfileType, spec.TracerID, msg))
				continue
			}
			pending = append(pending, i)
		}

		// Run AwaitSession -> Publish independently per spec so a slow/stalled
		// session cannot block or starve already-finished specs' publish budget.
		graceCtx, cancelGrace := context.WithTimeout(ctx, multiSpecAwaitGrace)
		defer cancelGrace()

		specErrs := make([]error, len(e.specs))
		var wg sync.WaitGroup
		for _, idx := range pending {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				spec := e.specs[idx]
				if err := e.stream.AwaitSession(graceCtx, types.ProfilingToolName, spec.TracerID); err != nil {
					log.Warnf("multi-spec await session failed for %s (%s): %v", spec.ProfileType, spec.TracerID, err)
					specErrs[idx] = fmt.Errorf("%s (%s): %w", spec.ProfileType, spec.TracerID, err)
					results[idx] = MetricResult{
						ProfileType: spec.ProfileType,
						TracerID:    spec.TracerID,
						Status:      "failed",
						Error:       sanitizeAwaitError(err),
					}
					return
				}
				if err := e.publisher.Publish(ctx, spec.TracerID); err != nil {
					log.Warnf("multi-spec publish failed for %s (%s): %v", spec.ProfileType, spec.TracerID, err)
					specErrs[idx] = fmt.Errorf("%s (%s): %w", spec.ProfileType, spec.TracerID, err)
					results[idx] = MetricResult{
						ProfileType: spec.ProfileType,
						TracerID:    spec.TracerID,
						Status:      "failed",
						Error:       sanitizePublishError(err),
					}
					return
				}
				results[idx] = MetricResult{
					ProfileType: spec.ProfileType,
					TracerID:    spec.TracerID,
					Status:      "completed",
				}
			}(idx)
		}
		wg.Wait()

		var succeededCount int
		for _, idx := range pending {
			if specErrs[idx] != nil {
				failedErrs = append(failedErrs, specErrs[idx])
			} else {
				succeededCount++
			}
		}

		if e.onResults != nil {
			e.onResults(results)
		}
		if succeededCount > 0 {
			return nil
		}
		if len(failedErrs) == 0 {
			return errors.New("finalize multi-spec profiler: all specs failed")
		}
		return fmt.Errorf("finalize multi-spec profiler: %w", errors.Join(failedErrs...))

	default:
		for _, spec := range e.specs {
			e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
		}
		return fmt.Errorf("finalize profiler: unsupported mode %d", mode)
	}
}

func (e *executor) withOutput(action string, err error) error {
	if err == nil {
		return nil
	}
	output := e.process.Stdout()
	if stderr := e.process.Stderr(); len(stderr) > 0 {
		if len(output) > 0 {
			output = append(output, '\n')
		}
		output = append(output, stderr...)
	}
	return &samplerError{cause: fmt.Errorf("%s: %w", action, err), output: string(output)}
}

type samplerError struct {
	cause  error
	output string
}

func (e *samplerError) Error() string {
	if e.output == "" {
		return e.cause.Error()
	}
	return e.cause.Error() + "; output: " + e.output
}
func (e *samplerError) Unwrap() error         { return e.cause }
func (e *samplerError) SamplerOutput() string { return e.output }
