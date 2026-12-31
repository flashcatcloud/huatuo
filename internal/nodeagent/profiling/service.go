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

// Package profiling adapts typed profiling requests to Node operations.
package profiling

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

// CapabilityMultiNative indicates that the local profiler binary supports
// multi-spec native eBPF consolidation (--spec).
const CapabilityMultiNative = "multi_native"

const (
	capabilityProbeTimeout = 3 * time.Second
	maxRetainedResults     = 512
)

// MetricSpec identifies one metric within a consolidated multi-spec native request.
type MetricSpec struct {
	ProfileType string `json:"profile_type"`
	TracerID    string `json:"tracer_id"`
}

// MetricResult reports the per-spec outcome of a consolidated multi-spec run.
type MetricResult struct {
	ProfileType string `json:"profile_type"`
	TracerID    string `json:"tracer_id"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

// ProbeCapabilities inspects the configured profiler binary once to determine
// supported node capabilities (such as "multi_native").
func ProbeCapabilities(profilerPath string) []string {
	if profilerPath == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), capabilityProbeTimeout)
	defer cancel()
	out, _ := exec.CommandContext(ctx, profilerPath, "--help").CombinedOutput()
	if strings.Contains(string(out), "--spec") {
		return []string{CapabilityMultiNative}
	}
	return nil
}

var (
	// ErrInvalidRequest indicates that profiling parameters are inconsistent.
	ErrInvalidRequest = errors.New("node profiling: invalid request")
	// ErrEnvironmentUnsupported indicates that this node cannot run a valid request.
	ErrEnvironmentUnsupported = errors.New("node profiling: environment unsupported")
)

// Config contains Node-local profiler implementation settings.
type Config struct {
	ProfilerPath         string
	ToolstreamSocketPath string
	NodeAPIAddress       string
	// ToolDir is the shared root of external profiling tools.
	ToolDir                 string
	AggregationInterval     time.Duration
	MaxConcurrentProcesses  int
	CommandOutputLimitBytes int
	ToolstreamServer        *toolstream.Server
	ResultPublisher         ResultPublisher
}

// ResultPublisher owns the durable result commit marker.
type ResultPublisher interface {
	Publish(ctx context.Context, requestID string) error
}

// StartRequest contains one validated profiling operation request.
type StartRequest struct {
	OffCPUPhase profilingdomain.OffCPUPhase
	HostPID     int
	Freq        int
	RequestID   string
	Duration    time.Duration
	Scope       observation.Scope
	ContainerID string
	Spec        profilingdomain.Spec
	Specs       []MetricSpec
}

// Service validates profiling requests and delegates lifecycle ownership.
type Service struct {
	manager      *operation.Manager
	config       Config
	capabilities []string

	resultsMu     sync.RWMutex
	metricResults map[string][]MetricResult
	resultOrder   []string
}

// NewService constructs a profiling service without starting tools.
func NewService(manager *operation.Manager, config *Config) (*Service, error) {
	if manager == nil {
		return nil, errors.New("create node profiling service: operation manager is required")
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	return &Service{
		manager:       manager,
		config:        *config,
		capabilities:  ProbeCapabilities(config.ProfilerPath),
		metricResults: make(map[string][]MetricResult),
	}, nil
}

// Capabilities returns the cached capabilities supported by the configured profiler binary.
func (s *Service) Capabilities() []string {
	if s == nil || len(s.capabilities) == 0 {
		return nil
	}
	out := make([]string, len(s.capabilities))
	copy(out, s.capabilities)
	return out
}

// MetricResults returns the per-spec results recorded for a multi-spec operation.
func (s *Service) MetricResults(requestID string) []MetricResult {
	if s == nil || requestID == "" {
		return nil
	}
	s.resultsMu.RLock()
	res := s.metricResults[requestID]
	s.resultsMu.RUnlock()
	if len(res) == 0 {
		return nil
	}
	out := make([]MetricResult, len(res))
	copy(out, res)
	return out
}

func (s *Service) recordMetricResults(requestID string, results []MetricResult) {
	if s == nil || requestID == "" || len(results) == 0 {
		return
	}
	copied := make([]MetricResult, len(results))
	copy(copied, results)

	s.resultsMu.Lock()
	defer s.resultsMu.Unlock()
	if s.metricResults == nil {
		s.metricResults = make(map[string][]MetricResult)
	}
	if _, exists := s.metricResults[requestID]; !exists {
		s.resultOrder = append(s.resultOrder, requestID)
		for len(s.resultOrder) > maxRetainedResults {
			oldest := s.resultOrder[0]
			s.resultOrder = s.resultOrder[1:]
			delete(s.metricResults, oldest)
		}
	}
	s.metricResults[requestID] = copied
}

func (s *Service) clearMetricResults(requestID string) {
	if s == nil || requestID == "" {
		return
	}
	s.resultsMu.Lock()
	defer s.resultsMu.Unlock()
	if _, exists := s.metricResults[requestID]; !exists {
		return
	}
	delete(s.metricResults, requestID)
	for i, id := range s.resultOrder {
		if id == requestID {
			s.resultOrder = append(s.resultOrder[:i], s.resultOrder[i+1:]...)
			break
		}
	}
}

// Start validates the node environment before registering an operation.
func (s *Service) Start(
	_ context.Context,
	request *StartRequest,
) (operationSnapshot *operation.Operation, created bool, err error) {
	if err := validateRequest(request); err != nil {
		return nil, false, err
	}
	if existing, err := s.manager.GetByID(request.RequestID); err == nil {
		if existing.Kind == operation.KindProfiling {
			return existing, false, nil
		}
		return nil, false, operation.ErrRequestIDConflict
	} else if !errors.Is(err, operation.ErrNotFound) {
		return nil, false, err
	}
	if err := validateEnvironment(request, &s.config); err != nil {
		return nil, false, err
	}

	var (
		commandSpec executil.Spec
		resultFile  string
	)
	if len(request.Specs) > 0 {
		resultFile = filepath.Join(
			os.TempDir(),
			fmt.Sprintf("huatuo-profiler-result-%s-%d.json", request.RequestID, time.Now().UnixNano()),
		)
		commandSpec, err = buildCommandWithResultFile(request, &s.config, resultFile)
	} else {
		commandSpec, err = buildCommand(request, &s.config)
	}
	if err != nil {
		return nil, false, err
	}
	process, err := executil.New(commandSpec)
	if err != nil {
		return nil, false, fmt.Errorf("%w: build profiler process: %w", ErrInvalidRequest, err)
	}

	var execImpl operation.Executor
	if len(request.Specs) > 0 {
		execImpl = newMultiExecutor(
			process,
			s.config.ToolstreamServer,
			s.config.ResultPublisher,
			request.RequestID,
			request.Specs,
			resultFile,
			func(results []MetricResult) {
				s.recordMetricResults(request.RequestID, results)
			},
		)
	} else {
		execImpl = newExecutor(
			process,
			s.config.ToolstreamServer,
			s.config.ResultPublisher,
			request.RequestID,
		)
	}

	s.clearMetricResults(request.RequestID)

	return s.manager.Start(operation.StartRequest{
		RequestID:        request.RequestID,
		Kind:             operation.KindProfiling,
		Executor:         execImpl,
		ExecutionTimeout: request.Duration + 60*time.Second,
	})
}
