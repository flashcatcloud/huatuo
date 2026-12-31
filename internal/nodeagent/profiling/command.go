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
	"strconv"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

func buildCommand(request *StartRequest, config *Config) (executil.Spec, error) {
	return buildCommandWithResultFile(request, config, "")
}

func buildCommandWithResultFile(request *StartRequest, config *Config, resultFile string) (executil.Spec, error) {
	durationSeconds := int64(request.Duration / time.Second)
	aggregationInterval := min(config.AggregationInterval, request.Duration)
	if request.Spec.Language == profilingdomain.LanguagePython {
		aggregationInterval = request.Duration
	}

	if len(request.Specs) > 0 {
		args := []string{
			"--language", string(request.Spec.Language),
			"--duration", strconv.FormatInt(durationSeconds, 10),
			"--aggr-interval", strconv.FormatInt(int64(aggregationInterval/time.Second), 10),
			"--max-concurrent-procs", strconv.Itoa(config.MaxConcurrentProcesses),
			"--output-format", "remote",
			"--output-storage", config.ToolstreamSocketPath,
			"--huatuo-api-address", config.NodeAPIAddress,
			"--tool-path", config.ToolDir,
		}
		if request.HostPID > 0 {
			args = append(args, "--pid", strconv.Itoa(request.HostPID), "--thread-group")
		}
		if request.Scope == observation.ScopeContainer {
			args = append(args, "--container-id", request.ContainerID, "--thread-group")
		}
		if request.Freq > 0 {
			args = append(args, "--freq", strconv.Itoa(request.Freq))
		}
		for _, spec := range request.Specs {
			args = append(args, "--spec", spec.ProfileType+"="+spec.TracerID)
		}
		if resultFile != "" {
			args = append(args, "--result-file", resultFile)
		}
		return executil.Spec{
			Path:           config.ProfilerPath,
			Args:           args,
			MaxStdoutBytes: config.CommandOutputLimitBytes,
		}, nil
	}

	args := []string{
		"--type", string(request.Spec.Type),
		"--language", string(request.Spec.Language),
		"--duration", strconv.FormatInt(durationSeconds, 10),
		"--aggr-interval", strconv.FormatInt(int64(aggregationInterval/time.Second), 10),
		"--max-concurrent-procs", strconv.Itoa(config.MaxConcurrentProcesses),
		"--output-format", "remote",
		"--output-storage", config.ToolstreamSocketPath,
		"--tracer-id", request.RequestID,
		"--huatuo-api-address", config.NodeAPIAddress,
		"--tool-path", config.ToolDir,
	}
	if request.HostPID > 0 {
		args = append(args, "--pid", strconv.Itoa(request.HostPID))
		if request.Spec.Language == profilingdomain.LanguageC || request.Spec.Language == profilingdomain.LanguageGo || request.Spec.Language == profilingdomain.LanguageCPP {
			args = append(args, "--thread-group")
		}
	}
	if request.Scope == observation.ScopeContainer {
		args = append(args, "--container-id", request.ContainerID)
	}
	switch request.Spec.Type {
	case profilingdomain.TypeCPU:
		if request.Spec.Mode == profilingdomain.ModeOffCPU {
			args = append(args, "--cpu-mode", string(request.Spec.Mode))
			if request.OffCPUPhase != "" {
				args = append(args, "--offcpu-phase", string(request.OffCPUPhase))
			}
		}
	case profilingdomain.TypeMemory:
		args = append(args, "--memory-mode", string(request.Spec.Mode))
	}
	if request.Spec.BinaryMatchPath != "" {
		args = append(args, "--binary-match-path", request.Spec.BinaryMatchPath)
	}
	if request.Freq > 0 {
		args = append(args, "--freq", strconv.Itoa(request.Freq))
	}

	return executil.Spec{
		Path:           config.ProfilerPath,
		Args:           args,
		MaxStdoutBytes: config.CommandOutputLimitBytes,
	}, nil
}
