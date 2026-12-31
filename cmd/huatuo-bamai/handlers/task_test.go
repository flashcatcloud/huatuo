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

package handlers

import (
	"testing"

	"github.com/ccfos/huatuo/pkg/observation"
)

func TestHostCPURequest(t *testing.T) {
	for _, lang := range []string{"java", "python", "go", "c++"} {
		args := []string{"-t", "cpu", "-l", lang, "--pid", "42"}
		window := "10"
		if lang == "java" || lang == "python" {
			args = append(args, "--tool-path", "/opt/huatuo")
		} else {
			args = append(args, "--thread-group")
		}
		if lang == "python" {
			window = "30"
		}
		args = append(args, "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", window, "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock")
		req := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: args}
		exe := "/opt/huatuo/bin/huatuo-bamai"
		if _, err := parseHostTask(&req, exe); err != nil {
			t.Fatalf("%s: %v", lang, err)
		}
		for _, mutate := range []func(*NewTaskReq){
			func(r *NewTaskReq) { r.TracerName = "perf" },
			func(r *NewTaskReq) { r.RequestID = "different" },
			func(r *NewTaskReq) {
				r.RequestID = "cp..1"
				for i := range r.TracerArgs {
					if r.TracerArgs[i] == "cp-1" {
						r.TracerArgs[i] = "cp..1"
					}
				}
			},
			func(r *NewTaskReq) { r.TracerArgs[1] = "memory" },
			func(r *NewTaskReq) { r.TracerArgs[5] = "0" },
			func(r *NewTaskReq) { r.TracerArgs = append(r.TracerArgs, "--duration", "99") },
			func(r *NewTaskReq) { r.TracerArgs[len(r.TracerArgs)-1] = "/tmp/other.sock" },
		} {
			bad := req
			bad.TracerArgs = append([]string(nil), args...)
			mutate(&bad)
			if _, err := parseHostTask(&bad, exe); err == nil {
				t.Fatalf("accepted unexpected request %v", bad)
			}
		}
	}
}

func TestParseHostNativeModes(t *testing.T) {
	for _, tc := range []struct {
		flags       []string
		mode, phase string
	}{
		{[]string{"memory", "--memory-mode", "physical_alloc"}, "physical_alloc", ""},
		{[]string{"cpu", "--cpu-mode", "offcpu", "--offcpu-phase", "blocked"}, "offcpu", "blocked"},
		{[]string{"cpu", "--cpu-mode", "offcpu", "--offcpu-phase", "runqueue"}, "offcpu", "runqueue"},
	} {
		args := append([]string{"-t"}, tc.flags...)
		args = append(args, "-l", "c++", "--pid", "42", "--thread-group", "--tracer-id", "test", "--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock")
		req, err := parseHostTask(&NewTaskReq{RequestID: "test", TracerName: "profiler", DataType: "db-json", Timeout: 50, TracerArgs: args}, "")
		if err != nil || req.HostPID != 42 || string(req.Spec.Mode) != tc.mode || string(req.OffCPUPhase) != tc.phase {
			t.Fatalf("%v: request=%+v err=%v", tc.flags, req, err)
		}
	}
}

func TestContainerTaskRequest(t *testing.T) {
	const cid = "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25"
	exe := "/opt/huatuo/bin/huatuo-bamai"
	for _, lang := range []string{"java", "python", "go", "c++"} {
		args := []string{"-t", "cpu", "-l", lang, "--container-id", cid}
		window := "10"
		if lang == "java" || lang == "python" {
			args = append(args, "--tool-path", "/opt/huatuo")
		} else {
			args = append(args, "--thread-group")
		}
		if lang == "python" {
			window = "30"
		}
		args = append(args, "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", window, "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock")
		req := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: args}
		got, err := parseHostTask(&req, exe)
		if err != nil {
			t.Fatalf("%s: %v", lang, err)
		}
		if got.Scope != observation.ScopeContainer || got.ContainerID != cid || got.HostPID != 0 {
			t.Fatalf("%s: got scope=%q container=%q pid=%d", lang, got.Scope, got.ContainerID, got.HostPID)
		}
	}

	bad := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: []string{"-t", "cpu", "-l", "go", "--container-id", "", "--thread-group", "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock"}}
	if _, err := parseHostTask(&bad, exe); err == nil {
		t.Fatal("accepted an empty container id")
	}
}

func TestHostPIDRequestKeepsHostScope(t *testing.T) {
	args := []string{"-t", "cpu", "-l", "go", "--pid", "42", "--thread-group", "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock"}
	req := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: args}
	got, err := parseHostTask(&req, "/opt/huatuo/bin/huatuo-bamai")
	if err != nil {
		t.Fatal(err)
	}
	if got.Scope != observation.ScopeHost || got.HostPID != 42 || got.ContainerID != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestParseHostTaskOptionalFreq(t *testing.T) {
	exe := "/opt/huatuo/bin/huatuo-bamai"
	baseArgs := []string{"-t", "cpu", "-l", "python", "--pid", "42", "--tool-path", "/opt/huatuo", "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", "30", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock"}

	req := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: append(append([]string(nil), baseArgs...), "--freq", "25")}
	got, err := parseHostTask(&req, exe)
	if err != nil {
		t.Fatalf("parseHostTask with valid --freq: %v", err)
	}
	if got.Freq != 25 {
		t.Fatalf("got Freq=%d, want 25", got.Freq)
	}

	for _, badFreq := range []string{"0", "-1", "1001", "abc"} {
		bad := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: append(append([]string(nil), baseArgs...), "--freq", badFreq)}
		if _, err := parseHostTask(&bad, exe); err == nil {
			t.Fatalf("accepted invalid --freq %q", badFreq)
		}
	}

	offcpu := NewTaskReq{RequestID: "cp-1", TracerName: "profiler", Timeout: 50, DataType: "db-json", TracerArgs: []string{"-t", "cpu", "--cpu-mode", "offcpu", "--offcpu-phase", "blocked", "-l", "go", "--pid", "42", "--thread-group", "--tracer-id", "cp-1", "--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock", "--freq", "19"}}
	if _, err := parseHostTask(&offcpu, exe); err == nil {
		t.Fatal("accepted --freq for offcpu mode")
	}
}

func TestParseMultiHostTask(t *testing.T) {
	exe := "/opt/huatuo/bin/huatuo-bamai"
	specs := []TaskMetricSpec{
		{ProfileType: "cpu", TracerID: "rec-1-0"},
		{ProfileType: "offcpu:blocked", TracerID: "rec-1-1"},
		{ProfileType: "memory:physical_usage", TracerID: "rec-1-2"},
	}
	baseArgs := []string{
		"-l", "go", "--pid", "42", "--thread-group",
		"--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10",
		"--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock",
	}

	req := NewTaskReq{
		RequestID:  "rec-1",
		TracerName: "profiler",
		Timeout:    50,
		DataType:   "db-json",
		TracerArgs: append(append([]string(nil), baseArgs...), "--freq", "49"),
		Specs:      specs,
	}
	got, err := parseHostTask(&req, exe)
	if err != nil {
		t.Fatalf("parseHostTask(multi) error = %v", err)
	}
	if got.HostPID != 42 || got.Freq != 49 || len(got.Specs) != 3 || got.Specs[2].TracerID != "rec-1-2" {
		t.Fatalf("unexpected parsed multi request: %+v", got)
	}

	// Container target also works.
	cid := "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25"
	containerReq := req
	containerReq.TracerArgs = []string{
		"-l", "c++", "--container-id", cid, "--thread-group",
		"--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10",
		"--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock",
	}
	gotC, err := parseHostTask(&containerReq, exe)
	if err != nil {
		t.Fatalf("parseHostTask(multi container) error = %v", err)
	}
	if gotC.Scope != observation.ScopeContainer || gotC.ContainerID != cid {
		t.Fatalf("unexpected container multi request: %+v", gotC)
	}

	// Exact requestID match and requestID-prefix match are both accepted.
	exactAndPrefix := NewTaskReq{
		RequestID:  "rec-1",
		TracerName: "profiler",
		Timeout:    50,
		DataType:   "db-json",
		TracerArgs: baseArgs,
		Specs: []TaskMetricSpec{
			{ProfileType: "cpu", TracerID: "rec-1"},
			{ProfileType: "offcpu:blocked", TracerID: "rec-1-0"},
		},
	}
	if _, err := parseHostTask(&exactAndPrefix, exe); err != nil {
		t.Fatalf("parseHostTask(exact + prefixed tracer_id) error = %v", err)
	}

	// Rejects: duplicate tracer ID, freq without cpu, non-native language, <2 specs, bad tracer ID,
	// and cross-task / mismatched-prefix tracer IDs.
	badCases := []NewTaskReq{
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: baseArgs,
			Specs:      []TaskMetricSpec{{ProfileType: "cpu", TracerID: "rec-1-0"}, {ProfileType: "offcpu:blocked", TracerID: "rec-1-0"}},
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: append(append([]string(nil), baseArgs...), "--freq", "49"),
			Specs:      []TaskMetricSpec{{ProfileType: "offcpu:blocked", TracerID: "rec-1-0"}, {ProfileType: "offcpu:runqueue", TracerID: "rec-1-1"}},
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: []string{"-l", "java", "--pid", "42", "--thread-group", "--duration", "30", "--aggr-interval", "10", "--max-concurrent-procs", "10", "--output-format", "remote", "--output-storage", "/var/run/huatuo-toolstream.sock"},
			Specs:      specs,
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: baseArgs,
			Specs:      []TaskMetricSpec{{ProfileType: "cpu", TracerID: "rec-1-0"}},
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: baseArgs,
			Specs:      []TaskMetricSpec{{ProfileType: "cpu", TracerID: "../bad"}, {ProfileType: "offcpu:blocked", TracerID: "rec-1-1"}},
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: baseArgs,
			Specs:      []TaskMetricSpec{{ProfileType: "cpu", TracerID: "other-task-0"}, {ProfileType: "offcpu:blocked", TracerID: "rec-1-1"}},
		},
		{
			RequestID: "rec-1", TracerName: "profiler", Timeout: 50, DataType: "db-json",
			TracerArgs: baseArgs,
			Specs:      []TaskMetricSpec{{ProfileType: "cpu", TracerID: "rec-10"}, {ProfileType: "offcpu:blocked", TracerID: "rec-1-1"}},
		},
	}
	for i, bad := range badCases {
		if _, err := parseHostTask(&bad, exe); err == nil {
			t.Fatalf("bad case %d accepted: %+v", i, bad)
		}
	}
}
