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
	"os"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

const multiSpecAwaitGrace = 10 * time.Second

type executor struct {
	process    *executil.Process
	stream     *toolstream.Server
	publisher  ResultPublisher
	requestID  string
	specs      []MetricSpec
	resultFile string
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
	resultFile string,
	onResults func([]MetricResult),
) *executor {
	copied := make([]MetricSpec, len(specs))
	copy(copied, specs)
	return &executor{
		process:    process,
		stream:     stream,
		publisher:  publisher,
		requestID:  requestID,
		specs:      copied,
		resultFile: resultFile,
		onResults:  onResults,
	}
}

func (e *executor) Start(ctx context.Context) error {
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
			return fmt.Errorf("expect profiler result stream %s: %w", spec.TracerID, errors.Join(err, e.process.Close()))
		}
		registered = append(registered, spec.TracerID)
	}
	if err := e.process.Start(ctx); err != nil {
		for _, id := range registered {
			e.stream.CancelSession(types.ProfilingToolName, id)
		}
		if e.resultFile != "" {
			_ = os.Remove(e.resultFile)
		}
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
			if e.resultFile != "" {
				_ = os.Remove(e.resultFile)
			}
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
		return nil
	}
	defer func() { _ = os.Remove(e.resultFile) }()
	data, err := os.ReadFile(e.resultFile)
	if err != nil {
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
				errMsg = fr.Error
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
		var pending []int
		for i, spec := range e.specs {
			if fr, ok := fileResults[spec.TracerID]; ok && fr.Status == "failed" {
				e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
				results[i] = MetricResult{
					ProfileType: spec.ProfileType,
					TracerID:    spec.TracerID,
					Status:      "failed",
					Error:       fr.Error,
				}
				continue
			}
			pending = append(pending, i)
		}

		// Concurrently await remaining sessions with a bounded grace timeout.
		graceCtx, cancelGrace := context.WithTimeout(ctx, multiSpecAwaitGrace)
		defer cancelGrace()

		awaitErrs := make([]error, len(e.specs))
		var wg sync.WaitGroup
		for _, idx := range pending {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				awaitErrs[idx] = e.stream.AwaitSession(graceCtx, types.ProfilingToolName, e.specs[idx].TracerID)
			}(idx)
		}
		wg.Wait()

		var (
			ready      []int
			failedErrs []error
		)
		for _, idx := range pending {
			spec := e.specs[idx]
			if awaitErrs[idx] != nil {
				e.stream.CancelSession(types.ProfilingToolName, spec.TracerID)
				results[idx] = MetricResult{
					ProfileType: spec.ProfileType,
					TracerID:    spec.TracerID,
					Status:      "failed",
					Error:       awaitErrs[idx].Error(),
				}
				failedErrs = append(failedErrs, fmt.Errorf("%s (%s): %w", spec.ProfileType, spec.TracerID, awaitErrs[idx]))
				continue
			}
			ready = append(ready, idx)
		}

		// Concurrently publish all awaited-ok specs so one slow visibility poll
		// cannot starve the shared finalize timeout of the remaining specs.
		publishErrs := make([]error, len(e.specs))
		var pubWG sync.WaitGroup
		for _, idx := range ready {
			pubWG.Add(1)
			go func(idx int) {
				defer pubWG.Done()
				publishErrs[idx] = e.publisher.Publish(ctx, e.specs[idx].TracerID)
			}(idx)
		}
		pubWG.Wait()

		var succeededCount int
		for _, idx := range ready {
			spec := e.specs[idx]
			if pubErr := publishErrs[idx]; pubErr != nil {
				results[idx] = MetricResult{
					ProfileType: spec.ProfileType,
					TracerID:    spec.TracerID,
					Status:      "failed",
					Error:       pubErr.Error(),
				}
				failedErrs = append(failedErrs, fmt.Errorf("%s (%s): %w", spec.ProfileType, spec.TracerID, pubErr))
				continue
			}
			results[idx] = MetricResult{
				ProfileType: spec.ProfileType,
				TracerID:    spec.TracerID,
				Status:      "completed",
			}
			succeededCount++
		}

		for i, r := range results {
			if r.Status == "failed" && !containsIdx(pending, i) {
				failedErrs = append(failedErrs, fmt.Errorf("%s (%s): %s", r.ProfileType, r.TracerID, r.Error))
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

func containsIdx(slice []int, target int) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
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
