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
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiler/toolpath"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

func validateConfig(config *Config) error {
	if config == nil {
		return errors.New("create node profiling service: config is required")
	}
	switch {
	case config.ProfilerPath == "":
		return errors.New("create node profiling service: profiler path is required")
	case config.ToolstreamSocketPath == "":
		return errors.New("create node profiling service: toolstream socket path is required")
	case config.NodeAPIAddress == "":
		return errors.New("create node profiling service: node API address is required")
	case config.AggregationInterval <= 0:
		return errors.New("create node profiling service: aggregation interval must be positive")
	case config.MaxConcurrentProcesses < 0:
		return errors.New("create node profiling service: maximum concurrent processes must not be negative")
	case config.CommandOutputLimitBytes <= 0:
		return errors.New("create node profiling service: command output limit must be positive")
	case config.ToolstreamServer == nil:
		return errors.New("create node profiling service: Toolstream server is required")
	default:
		return nil
	}
}

// IsSupportedNativeProfileType reports whether profileType is a supported
// native eBPF metric for multi-spec consolidation.
func IsSupportedNativeProfileType(profileType string) bool {
	switch profileType {
	case "cpu",
		"offcpu:blocked", "offcpu:runqueue", "offcpu:all",
		"memory:physical_alloc", "memory:physical_usage", "memory:virtual_alloc":
		return true
	default:
		return false
	}
}

func isNativeLanguage(lang profilingdomain.Language) bool {
	return lang == profilingdomain.LanguageGo ||
		lang == profilingdomain.LanguageC ||
		lang == profilingdomain.LanguageCPP
}

func validateRequest(request *StartRequest) error {
	if request == nil {
		return fmt.Errorf("%w: request is required", ErrInvalidRequest)
	}
	if err := observation.ValidateScope(request.Scope, request.ContainerID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if len(request.Specs) > 0 {
		return validateMultiSpecRequest(request)
	}
	if err := request.Spec.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if request.HostPID != 0 {
		if request.HostPID < 1 || request.Scope != observation.ScopeHost {
			return fmt.Errorf("%w: invalid host PID profiling request", ErrInvalidRequest)
		}
	} else if !profilingdomain.SupportsScope(request.Spec.Language, request.Spec.Type, request.Scope) {
		return fmt.Errorf(
			"%w: scope %q is not supported for type %q and language %q",
			ErrInvalidRequest,
			request.Scope,
			request.Spec.Type,
			request.Spec.Language,
		)
	}
	if request.ContainerID != "" {
		if err := pod.ValidateContainerID(request.ContainerID); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
	}
	if request.Freq < 0 || request.Freq > 1000 {
		return fmt.Errorf("%w: frequency must be between 1 and 1000", ErrInvalidRequest)
	}
	if request.Freq > 0 && (request.Spec.Type != profilingdomain.TypeCPU || request.Spec.Mode != profilingdomain.ModeOnCPU) {
		return fmt.Errorf("%w: frequency is only supported for on-CPU profiling", ErrInvalidRequest)
	}
	return nil
}

var safeIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func isSafeIdentifier(id string) bool {
	return safeIdentifierPattern.MatchString(id) && !strings.Contains(id, "..")
}

func validateMultiSpecRequest(request *StartRequest) error {
	if !isSafeIdentifier(request.RequestID) {
		return fmt.Errorf("%w: invalid request_id %q", ErrInvalidRequest, request.RequestID)
	}
	if len(request.Specs) < 2 || len(request.Specs) > 10 {
		return fmt.Errorf("%w: multi-spec request must contain between 2 and 10 specs", ErrInvalidRequest)
	}
	if !isNativeLanguage(request.Spec.Language) {
		return fmt.Errorf("%w: multi-spec profiling is supported only for native languages (go, c, c++)", ErrInvalidRequest)
	}
	seenTracers := make(map[string]struct{}, len(request.Specs))
	seenTypes := make(map[string]struct{}, len(request.Specs))
	var hasCPU, hasMemory bool
	for _, spec := range request.Specs {
		if !IsSupportedNativeProfileType(spec.ProfileType) {
			return fmt.Errorf("%w: unsupported native profile type %q", ErrInvalidRequest, spec.ProfileType)
		}
		if !isSafeIdentifier(spec.TracerID) {
			return fmt.Errorf("%w: invalid tracer_id %q", ErrInvalidRequest, spec.TracerID)
		}
		if _, dup := seenTracers[spec.TracerID]; dup {
			return fmt.Errorf("%w: duplicate tracer_id %q", ErrInvalidRequest, spec.TracerID)
		}
		if _, dup := seenTypes[spec.ProfileType]; dup {
			return fmt.Errorf("%w: duplicate profile_type %q", ErrInvalidRequest, spec.ProfileType)
		}
		seenTracers[spec.TracerID] = struct{}{}
		seenTypes[spec.ProfileType] = struct{}{}
		if spec.ProfileType == "cpu" {
			hasCPU = true
		}
		if len(spec.ProfileType) >= 7 && spec.ProfileType[:7] == "memory:" {
			hasMemory = true
		}
	}
	if request.HostPID != 0 {
		if request.HostPID < 1 || request.Scope != observation.ScopeHost {
			return fmt.Errorf("%w: invalid host PID profiling request", ErrInvalidRequest)
		}
	} else if hasMemory && request.ContainerID == "" {
		return fmt.Errorf("%w: memory profiling requires a host PID or container ID", ErrInvalidRequest)
	}
	if request.ContainerID != "" {
		if err := pod.ValidateContainerID(request.ContainerID); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
	}
	if request.Freq < 0 || request.Freq > 1000 {
		return fmt.Errorf("%w: frequency must be between 1 and 1000", ErrInvalidRequest)
	}
	if request.Freq > 0 && !hasCPU {
		return fmt.Errorf("%w: frequency is only supported when an on-CPU (cpu) spec is present", ErrInvalidRequest)
	}
	return nil
}

func validateEnvironment(request *StartRequest, config *Config) error {
	if config.ResultPublisher == nil {
		return fmt.Errorf("%w: profiling result storage is not configured", ErrEnvironmentUnsupported)
	}
	if err := validateExecutable(config.ProfilerPath); err != nil {
		return fmt.Errorf("%w: %w", ErrEnvironmentUnsupported, err)
	}
	if request.ContainerID != "" {
		container, err := pod.ContainerByID(request.ContainerID)
		if err != nil {
			return fmt.Errorf("%w: resolve container %q: %w", ErrEnvironmentUnsupported, request.ContainerID, err)
		}
		if container == nil {
			return fmt.Errorf("%w: container %q was not found", ErrEnvironmentUnsupported, request.ContainerID)
		}
	}

	if err := toolpath.Validate(request.Spec.Language, config.ToolDir); err != nil {
		return fmt.Errorf("%w: %w", ErrEnvironmentUnsupported, err)
	}
	return nil
}

func validateExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("executable %q is unavailable: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("executable %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("executable %q has no execute permission", path)
	}
	return nil
}
