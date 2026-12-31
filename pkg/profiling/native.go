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
	"fmt"
	"regexp"
	"strings"
)

const (
	// MinSampleFreq is the minimum supported CPU sampling frequency in Hz.
	MinSampleFreq = 1
	// MaxSampleFreq is the maximum supported CPU sampling frequency in Hz.
	MaxSampleFreq = 1000
)

var safeIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// IsValidSampleFreq reports whether freq is within [MinSampleFreq, MaxSampleFreq].
func IsValidSampleFreq(freq int) bool {
	return freq >= MinSampleFreq && freq <= MaxSampleFreq
}

// IsSafeIdentifier reports whether id is safe for use in file paths and protocol
// headers (alphanumeric prefix, bounded length, and no ".." traversal sequences).
func IsSafeIdentifier(id string) bool {
	return safeIdentifierPattern.MatchString(id) && !strings.Contains(id, "..")
}

// IsScopedTracerID reports whether tracerID is a safe identifier scoped to
// requestID (either equal to requestID or prefixed with requestID + "-").
func IsScopedTracerID(requestID, tracerID string) bool {
	if !IsSafeIdentifier(requestID) || !IsSafeIdentifier(tracerID) {
		return false
	}
	return tracerID == requestID || strings.HasPrefix(tracerID, requestID+"-")
}

// IsNativeLanguage reports whether language uses the native eBPF profiler implementation.
func IsNativeLanguage(language Language) bool {
	return language == LanguageGo || language == LanguageC || language == LanguageCPP
}

// ParseNativeProfileType parses a consolidated native multi-spec profile type
// (e.g. "cpu", "offcpu:blocked", "memory:physical_usage") into its Type, Mode,
// and OffCPUPhase.
func ParseNativeProfileType(profileType string) (Type, Mode, OffCPUPhase, error) {
	switch profileType {
	case "cpu":
		return TypeCPU, ModeOnCPU, OffCPUPhaseUnknown, nil
	case "offcpu:blocked":
		return TypeCPU, ModeOffCPU, OffCPUPhaseBlocked, nil
	case "offcpu:runqueue":
		return TypeCPU, ModeOffCPU, OffCPUPhaseRunqueue, nil
	case "offcpu:all":
		return TypeCPU, ModeOffCPU, OffCPUPhaseAll, nil
	case "memory:physical_alloc":
		return TypeMemory, ModePhysicalAlloc, OffCPUPhaseUnknown, nil
	case "memory:physical_usage":
		return TypeMemory, ModePhysicalUsage, OffCPUPhaseUnknown, nil
	case "memory:virtual_alloc":
		return TypeMemory, ModeVirtualAlloc, OffCPUPhaseUnknown, nil
	default:
		return TypeUnknown, ModeUnknown, OffCPUPhaseUnknown, fmt.Errorf("unsupported native profile type %q", profileType)
	}
}

// IsSupportedNativeProfileType reports whether profileType is a supported
// native eBPF metric for multi-spec consolidation.
func IsSupportedNativeProfileType(profileType string) bool {
	_, _, _, err := ParseNativeProfileType(profileType)
	return err == nil
}
