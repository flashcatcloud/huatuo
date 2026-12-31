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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

func testProfilingConfig(t *testing.T) *Config {
	t.Helper()
	stream, err := toolstream.NewServer(t.TempDir() + "/toolstream.sock")
	if err != nil {
		t.Fatalf("toolstream.NewServer() error = %v", err)
	}
	return &Config{
		ProfilerPath:            "/opt/huatuo/profiler",
		ToolstreamSocketPath:    "/var/run/huatuo-toolstream.sock",
		NodeAPIAddress:          "127.0.0.1:19704",
		ToolDir:                 "/opt/huatuo/tools",
		AggregationInterval:     10 * time.Second,
		MaxConcurrentProcesses:  4,
		CommandOutputLimitBytes: 4096,
		ToolstreamServer:        stream,
	}
}

func testProfilingRequest() *StartRequest {
	return &StartRequest{
		RequestID: "job-1",
		Duration:  time.Minute,
		Scope:     observation.ScopeHost,
		Spec: profilingdomain.Spec{
			Type:     profilingdomain.TypeCPU,
			Language: profilingdomain.LanguageGo,
			Mode:     profilingdomain.ModeOnCPU,
		},
	}
}

func TestBuildCommandUsesTypedRequestWithoutShellExpansion(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	request.Spec.Mode = profilingdomain.ModeOffCPU
	request.Spec.BinaryMatchPath = "/usr/bin/service worker"

	spec, err := buildCommand(request, config)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	want := []string{
		"--type", "cpu",
		"--language", "go",
		"--duration", "60",
		"--aggr-interval", "10",
		"--max-concurrent-procs", "4",
		"--output-format", "remote",
		"--output-storage", "/var/run/huatuo-toolstream.sock",
		"--tracer-id", "job-1",
		"--huatuo-api-address", "127.0.0.1:19704",
		"--tool-path", "/opt/huatuo/tools",
		"--cpu-mode", "offcpu",
		"--binary-match-path", "/usr/bin/service worker",
	}
	if spec.Path != config.ProfilerPath || !slices.Equal(spec.Args, want) {
		t.Fatalf("command spec = %+v, want args %q", spec, want)
	}
	if spec.MaxStdoutBytes != config.CommandOutputLimitBytes {
		t.Fatalf("MaxStdoutBytes = %d", spec.MaxStdoutBytes)
	}
}

func TestBuildCommandUsesOnePythonAggregationWindow(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	request.Duration = 45 * time.Second
	request.Scope = observation.ScopeContainer
	request.ContainerID = strings.Repeat("a", 64)
	request.Spec.Language = profilingdomain.LanguagePython
	request.Spec.BinaryMatchPath = "/usr/bin/python"

	spec, err := buildCommand(request, config)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	for _, value := range []string{
		"--aggr-interval 45",
		"--container-id " + request.ContainerID,
		"--tool-path /opt/huatuo/tools",
	} {
		if !strings.Contains(joined, value) {
			t.Fatalf("command args = %q, want %q", joined, value)
		}
	}
}

func TestValidateRequestRejectsUnsupportedScope(t *testing.T) {
	request := testProfilingRequest()
	request.Spec.Language = profilingdomain.LanguageJava
	err := validateRequest(request)
	if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("validateRequest() error = %v", err)
	}
}

func TestBuildCommandPassesSharedToolDir(t *testing.T) {
	for _, language := range []profilingdomain.Language{
		profilingdomain.LanguageJava, profilingdomain.LanguagePython, profilingdomain.LanguageGo,
	} {
		t.Run(string(language), func(t *testing.T) {
			config := testProfilingConfig(t)
			config.ToolDir = "/opt/profiling tools"
			request := testProfilingRequest()
			request.Spec.Language = language
			command, err := buildCommand(request, config)
			if err != nil {
				t.Fatal(err)
			}
			index := slices.Index(command.Args, "--tool-path")

			if index == -1 || index+1 >= len(command.Args) || command.Args[index+1] != config.ToolDir {
				t.Fatalf("command args = %q, want shared root as one --tool-path argument", command.Args)
			}
		})
	}
}

func TestBuildCommandOptionalFreq(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	command, err := buildCommand(request, config)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(command.Args, "--freq") {
		t.Fatalf("unexpected --freq in default command args: %v", command.Args)
	}

	request.Freq = 19
	command, err = buildCommand(request, config)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.Index(command.Args, "--freq")
	if idx == -1 || idx+1 >= len(command.Args) || command.Args[idx+1] != "19" {
		t.Fatalf("command args = %v, want --freq 19", command.Args)
	}
}

func TestBuildCommandMultiSpec(t *testing.T) {
	config := testProfilingConfig(t)
	request := &StartRequest{
		RequestID: "rec-1",
		Duration:  30 * time.Second,
		Scope:     observation.ScopeHost,
		HostPID:   42,
		Freq:      49,
		Spec: profilingdomain.Spec{
			Language: profilingdomain.LanguageGo,
		},
		Specs: []MetricSpec{
			{ProfileType: "cpu", TracerID: "rec-1-0"},
			{ProfileType: "offcpu:blocked", TracerID: "rec-1-1"},
			{ProfileType: "memory:physical_usage", TracerID: "rec-1-2"},
		},
	}

	cmd, err := buildCommandWithResultFile(request, config, "/tmp/res-1.json")
	if err != nil {
		t.Fatalf("buildCommandWithResultFile() error = %v", err)
	}
	for _, forbidden := range []string{"--type", "--tracer-id", "--cpu-mode", "--memory-mode", "--offcpu-phase"} {
		if slices.Contains(cmd.Args, forbidden) {
			t.Fatalf("unexpected %s in multi-spec args: %v", forbidden, cmd.Args)
		}
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"--language go",
		"--pid 42",
		"--thread-group",
		"--freq 49",
		"--spec cpu=rec-1-0",
		"--spec offcpu:blocked=rec-1-1",
		"--spec memory:physical_usage=rec-1-2",
		"--result-file /tmp/res-1.json",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("args = %q, want %q", joined, want)
		}
	}
}

func TestValidateMultiSpecRequest(t *testing.T) {
	base := func() *StartRequest {
		return &StartRequest{
			RequestID: "rec-1",
			Duration:  30 * time.Second,
			Scope:     observation.ScopeHost,
			HostPID:   42,
			Spec:      profilingdomain.Spec{Language: profilingdomain.LanguageGo},
			Specs: []MetricSpec{
				{ProfileType: "cpu", TracerID: "rec-1-0"},
				{ProfileType: "offcpu:blocked", TracerID: "rec-1-1"},
			},
		}
	}

	if err := validateRequest(base()); err != nil {
		t.Fatalf("valid multi-spec rejected: %v", err)
	}

	// Freq allowed when cpu is present.
	rFreq := base()
	rFreq.Freq = 49
	if err := validateRequest(rFreq); err != nil {
		t.Fatalf("valid multi-spec with freq rejected: %v", err)
	}

	// Freq rejected when cpu is absent.
	rNoCPUFreq := base()
	rNoCPUFreq.Specs = []MetricSpec{
		{ProfileType: "offcpu:blocked", TracerID: "rec-1-0"},
		{ProfileType: "offcpu:runqueue", TracerID: "rec-1-1"},
	}
	rNoCPUFreq.Freq = 49
	if err := validateRequest(rNoCPUFreq); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for freq without cpu, got %v", err)
	}

	// Non-native language rejected.
	rJava := base()
	rJava.Spec.Language = profilingdomain.LanguageJava
	if err := validateRequest(rJava); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for java, got %v", err)
	}

	// Duplicate tracer ID rejected.
	rDup := base()
	rDup.Specs[1].TracerID = "rec-1-0"
	if err := validateRequest(rDup); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for duplicate tracer ID, got %v", err)
	}
}

func TestProbeCapabilities(t *testing.T) {
	dir := t.TempDir()
	withSpec := filepath.Join(dir, "profiler-new")
	if err := os.WriteFile(withSpec, []byte("#!/bin/sh\necho '   --spec value  multi-spec'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	withoutSpec := filepath.Join(dir, "profiler-old")
	if err := os.WriteFile(withoutSpec, []byte("#!/bin/sh\necho '   --type value'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := ProbeCapabilities(withSpec); !slices.Equal(got, []string{"multi_native"}) {
		t.Fatalf("ProbeCapabilities(new) = %v, want [multi_native]", got)
	}
	if got := ProbeCapabilities(withoutSpec); len(got) != 0 {
		t.Fatalf("ProbeCapabilities(old) = %v, want empty", got)
	}
	if got := ProbeCapabilities(filepath.Join(dir, "missing")); len(got) != 0 {
		t.Fatalf("ProbeCapabilities(missing) = %v, want empty", got)
	}
}
