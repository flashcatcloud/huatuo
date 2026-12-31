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

import "testing"

func TestIsValidSampleFreq(t *testing.T) {
	if !IsValidSampleFreq(MinSampleFreq) || !IsValidSampleFreq(MaxSampleFreq) || !IsValidSampleFreq(99) {
		t.Fatal("expected valid frequencies to pass")
	}
	for _, bad := range []int{-1, 0, 1001} {
		if IsValidSampleFreq(bad) {
			t.Fatalf("IsValidSampleFreq(%d) = true, want false", bad)
		}
	}
}

func TestIsSafeIdentifier(t *testing.T) {
	for _, good := range []string{"req-1", "a.b_c+d-0", "0"} {
		if !IsSafeIdentifier(good) {
			t.Fatalf("IsSafeIdentifier(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", ".", "..", "a..b", "../x", "-bad", "a/b", "a b"} {
		if IsSafeIdentifier(bad) {
			t.Fatalf("IsSafeIdentifier(%q) = true, want false", bad)
		}
	}
}

func TestIsScopedTracerID(t *testing.T) {
	for _, tc := range []struct {
		req, tracer string
		want        bool
	}{
		{"rec-1", "rec-1", true},
		{"rec-1", "rec-1-0", true},
		{"rec-1", "rec-1-cpu", true},
		{"rec-1", "rec-10", false},
		{"rec-1", "rec-1_0", false},
		{"rec-1", "other-0", false},
		{"rec-1", "../rec-1-0", false},
		{"../bad", "../bad-0", false},
	} {
		if got := IsScopedTracerID(tc.req, tc.tracer); got != tc.want {
			t.Errorf("IsScopedTracerID(%q, %q) = %v, want %v", tc.req, tc.tracer, got, tc.want)
		}
	}
}

func TestIsNativeLanguage(t *testing.T) {
	for _, lang := range []Language{LanguageGo, LanguageC, LanguageCPP} {
		if !IsNativeLanguage(lang) {
			t.Fatalf("IsNativeLanguage(%q) = false, want true", lang)
		}
	}
	for _, lang := range []Language{LanguageJava, LanguagePython, LanguageUnknown, Language("rust")} {
		if IsNativeLanguage(lang) {
			t.Fatalf("IsNativeLanguage(%q) = true, want false", lang)
		}
	}
}

func TestParseNativeProfileType(t *testing.T) {
	cases := []struct {
		raw   string
		typ   Type
		mode  Mode
		phase OffCPUPhase
	}{
		{"cpu", TypeCPU, ModeOnCPU, OffCPUPhaseUnknown},
		{"offcpu:blocked", TypeCPU, ModeOffCPU, OffCPUPhaseBlocked},
		{"offcpu:runqueue", TypeCPU, ModeOffCPU, OffCPUPhaseRunqueue},
		{"offcpu:all", TypeCPU, ModeOffCPU, OffCPUPhaseAll},
		{"memory:physical_alloc", TypeMemory, ModePhysicalAlloc, OffCPUPhaseUnknown},
		{"memory:physical_usage", TypeMemory, ModePhysicalUsage, OffCPUPhaseUnknown},
		{"memory:virtual_alloc", TypeMemory, ModeVirtualAlloc, OffCPUPhaseUnknown},
	}
	for _, tc := range cases {
		typ, mode, phase, err := ParseNativeProfileType(tc.raw)
		if err != nil {
			t.Fatalf("ParseNativeProfileType(%q) error = %v", tc.raw, err)
		}
		if typ != tc.typ || mode != tc.mode || phase != tc.phase {
			t.Fatalf("ParseNativeProfileType(%q) = (%q,%q,%q), want (%q,%q,%q)", tc.raw, typ, mode, phase, tc.typ, tc.mode, tc.phase)
		}
		if !IsSupportedNativeProfileType(tc.raw) {
			t.Fatalf("IsSupportedNativeProfileType(%q) = false, want true", tc.raw)
		}
	}
	for _, bad := range []string{"", "memory", "offcpu", "memory:object_alloc", "unknown"} {
		if _, _, _, err := ParseNativeProfileType(bad); err == nil {
			t.Fatalf("ParseNativeProfileType(%q) = nil, want error", bad)
		}
		if IsSupportedNativeProfileType(bad) {
			t.Fatalf("IsSupportedNativeProfileType(%q) = true, want false", bad)
		}
	}
}
