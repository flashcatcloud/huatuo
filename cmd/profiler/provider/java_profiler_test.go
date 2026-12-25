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
	"testing"

	pcontext "github.com/ccfos/huatuo/internal/profiler/context"
	"github.com/ccfos/huatuo/internal/profiler/output"
	"github.com/ccfos/huatuo/pkg/profiling"
)

func TestJavaParseOptionsKeepsProfilerNames(t *testing.T) {
	tests := []struct {
		typ      profiling.Type
		wantName string
	}{
		{typ: profiling.TypeCPU, wantName: "java-cpu"},
		{typ: profiling.TypeMemory, wantName: "java-mem"},
	}

	for _, tt := range tests {
		t.Run(string(tt.typ), func(t *testing.T) {
			_, _, name, err := javaParseOptions(&pcontext.ProfilerContext{Type: tt.typ})
			if err != nil {
				t.Fatalf("javaParseOptions() error = %v", err)
			}
			if name != tt.wantName {
				t.Fatalf("name = %q, want %q", name, tt.wantName)
			}
		})
	}
}

func TestJavaSamplingIntervalAndSampleRateAvoidMsTruncation(t *testing.T) {
	tests := []struct {
		freq         int
		wantInterval string
		wantRate     int64
	}{
		{freq: 1, wantInterval: "1000000us", wantRate: 1},
		{freq: 99, wantInterval: "10101us", wantRate: 99},
		{freq: 501, wantInterval: "1996us", wantRate: 501},
		{freq: 600, wantInterval: "1666us", wantRate: 600},
		{freq: 1000, wantInterval: "1000us", wantRate: 1000},
	}

	for _, tt := range tests {
		args := javaCPUBaseArgs(tt.freq)
		if len(args) < 4 || args[2] != "-i" || args[3] != tt.wantInterval {
			t.Fatalf("javaCPUBaseArgs(%d) = %v, want -i %s", tt.freq, args, tt.wantInterval)
		}
		opt, _, _, err := javaParseOptions(&pcontext.ProfilerContext{
			Type: profiling.TypeCPU,
			Freq: tt.freq,
		})
		if err != nil {
			t.Fatalf("javaParseOptions(%d) error = %v", tt.freq, err)
		}
		if opt.SampleRate != tt.wantRate {
			t.Fatalf("javaParseOptions(%d).SampleRate = %d, want %d", tt.freq, opt.SampleRate, tt.wantRate)
		}
	}
}

func TestNewJavaAggregatorUsesOneShotAggregation(t *testing.T) {
	t.Parallel()

	pctx := &pcontext.ProfilerContext{OutputFormat: output.FormatCollapsed}
	if _, err := newJavaAggregator(pctx); err != nil {
		t.Fatalf("newJavaAggregator() error=%v", err)
	}
	if !pctx.IsOneShotAgg {
		t.Fatal("newJavaAggregator() did not enable one-shot aggregation")
	}
}

func TestNativeProfilersRejectMultiplePIDs(t *testing.T) {
	t.Parallel()

	pctx := &pcontext.ProfilerContext{PIDs: []int{123, 456}}
	tests := []struct {
		name      string
		start     func(*pcontext.ProfilerContext) error
		wantError string
	}{
		{
			name:      "CPU",
			start:     (&cpuNativeProfiler{}).Start,
			wantError: "start native CPU profiler: multiple PIDs are not supported",
		},
		{
			name:      "memory",
			start:     (&memNativeProfiler{}).Start,
			wantError: "start native memory profiler: multiple PIDs are not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.start(pctx)
			if err == nil || err.Error() != tt.wantError {
				t.Fatalf("Start() error=%v, want %q", err, tt.wantError)
			}
		})
	}
}
