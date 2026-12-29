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

package java

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/profiler"
	profilerexec "github.com/ccfos/huatuo/internal/profiler/exec"
)

const (
	asprofFilePollInterval = 100 * time.Millisecond
	windowProtocol         = "window-completion-v1"
)

type collapsedFileCollector struct {
	pids           []int
	pidsToFilePath map[int]string
	enqueueSample  func(profiler.SampleOutput) error
	nextSequence   map[int]uint64
}

func newCollapsedFileCollector(pids []int, paths map[int]string, enqueue func(profiler.SampleOutput) error) *collapsedFileCollector {
	return &collapsedFileCollector{
		pids: append([]int(nil), pids...), pidsToFilePath: paths,
		enqueueSample: enqueue, nextSequence: make(map[int]uint64),
	}
}

func (c *collapsedFileCollector) run(ctx context.Context) error {
	ticker := time.NewTicker(asprofFilePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := c.scanOutputFiles(); err != nil {
				return err
			}
			complete, err := c.complete()
			if err != nil {
				return err
			}
			if complete {
				return nil
			}
		}
	}
}

// The agent publishes immutable windows by rename in strict 0..N sequence.
// Probe the next expected window path directly in O(1) instead of globbing /tmp.
func (c *collapsedFileCollector) scanOutputFiles() error {
	var errs []error
	for _, pid := range c.pids {
		pattern := c.pidsToFilePath[pid]
		for {
			path, err := windowPath(pattern, c.nextSequence[pid])
			if err != nil {
				errs = append(errs, err)
				break
			}
			data, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err == nil {
				err = c.enqueueSample(profiler.SampleOutput{PID: pid, Output: string(data)})
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("deliver Java window %q (file retained): %w", path, err))
				break
			}
			c.nextSequence[pid]++
			// Queue acceptance is not export completion. Retain the session files
			// until CleanupJavaSession runs after export handoff succeeds.
		}
	}
	return errors.Join(errs...)
}

func windowPath(pattern string, seq uint64) (string, error) {
	prefix, suffix, ok := strings.Cut(pattern, "*")
	if !ok || strings.Contains(suffix, "*") {
		return "", fmt.Errorf("invalid collapsed output pattern %q", pattern)
	}
	return prefix + strconv.FormatUint(seq, 10) + suffix, nil
}

func completionMarkerPath(pattern string) (string, error) {
	prefix, ok := strings.CutSuffix(pattern, "-*.collapsed")
	if !ok || prefix == "" {
		return "", fmt.Errorf("invalid collapsed output pattern %q", pattern)
	}
	return prefix + ".complete", nil
}

func (c *collapsedFileCollector) cleanup() error {
	var errs []error
	for _, pid := range c.pids {
		pattern := c.pidsToFilePath[pid]
		for seq := uint64(0); seq < c.nextSequence[pid]; seq++ {
			path, err := windowPath(pattern, seq)
			if err != nil {
				errs = append(errs, err)
				break
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove Java window %q: %w", path, err))
			}
		}
		markerPath, err := completionMarkerPath(pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove Java completion %q: %w", markerPath, err))
		}
	}
	return errors.Join(errs...)
}

// cleanupRolledBackSessionFiles removes window files and the completion marker
// emitted when a partially started multi-PID session is rolled back via finish.
func cleanupRolledBackSessionFiles(pattern string) error {
	markerPath, err := completionMarkerPath(pattern)
	if err != nil {
		return err
	}
	var errs []error
	for seq := uint64(0); ; seq++ {
		path, err := windowPath(pattern, seq)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if err := os.Remove(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			errs = append(errs, fmt.Errorf("remove rolled-back Java window %q: %w", path, err))
			break
		}
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("remove rolled-back Java completion %q: %w", markerPath, err))
	}
	return errors.Join(errs...)
}

func (c *collapsedFileCollector) complete() (bool, error) {
	all := true
	for _, pid := range c.pids {
		path, err := completionMarkerPath(c.pidsToFilePath[pid])
		if err != nil {
			return false, err
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			all = false
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read Java completion %q: %w", path, err)
		}
		fields := strings.Split(string(data), "\n")
		if len(fields) != 3 || fields[0] != windowProtocol || fields[2] != "" {
			return false, fmt.Errorf("invalid Java completion marker %q", path)
		}
		last, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || last == ^uint64(0) {
			return false, fmt.Errorf("invalid Java final sequence in %q", path)
		}
		// The marker may have appeared after the preceding window scan.
		if c.nextSequence[pid] < last+1 {
			if err := c.scanOutputFiles(); err != nil {
				return false, err
			}
		}
		if c.nextSequence[pid] != last+1 {
			return false, fmt.Errorf("incomplete Java session for PID %d: delivered %d windows, expected %d; files retained", pid, c.nextSequence[pid], last+1)
		}
	}
	return all, nil
}

func finishAsprofSampling(ctx context.Context, opt *AsprofSamplingOption, collector *collapsedFileCollector) error {
	stopErr := stopAsprofSampling(ctx, opt)
	scanErr := collector.scanOutputFiles()
	complete, completeErr := collector.complete()
	if !complete && completeErr == nil {
		completeErr = fmt.Errorf("Java completion marker missing; session files retained")
	}
	return errors.Join(stopErr, scanErr, completeErr)
}

func stopAsprofSampling(ctx context.Context, opt *AsprofSamplingOption) error {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), asprofCommandTimeout)
	defer cancel()
	results := profilerexec.RunAsyncProfiler(finalCtx, opt.activePIDList(), asprofPath(opt.ToolPath), func(pid int) []string {
		return finishArgs(pid, opt.SessionID, opt.OutFilePrefix)
	})
	opt.markStopped(results)
	return errors.Join(finalCtx.Err(), profilerexec.Verify(results))
}
