/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kernelrel_test

import (
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/kernelrel"
)

// TestFloor pins the agent's kernel floor at 6.8.
func TestFloor(t *testing.T) {
	v, ok := kernelrel.Parse(kernelrel.AgentFloor)
	if !ok {
		t.Fatalf("AgentFloor %q does not parse", kernelrel.AgentFloor)
	}
	want := kernelrel.Version{Major: 6, Minor: 8}
	if v != want || kernelrel.Floor() != want {
		t.Fatalf("floor = %v (Floor() %v), want %v", v, kernelrel.Floor(), want)
	}
	if got := kernelrel.Floor().String(); got != "6.8" {
		t.Fatalf("Floor().String() = %q, want 6.8", got)
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		rel          string
		major, minor int
		ok           bool
	}{
		{"6.8.0-55-generic", 6, 8, true},
		{"6.12.9-200.fc41.x86_64", 6, 12, true},
		{"5.14.0-503.el9.x86_64", 5, 14, true},
		{"6.15-rc2", 6, 15, true},
		{"6.8", 6, 8, true},
		{"6.8.0-1015-azure\n", 6, 8, true},
		{" 6.1.0-28-amd64 ", 6, 1, true},
		{"10.0.0", 10, 0, true},
		{"", 0, 0, false},
		{"6", 0, 0, false},
		{"6.", 0, 0, false},
		{".8", 0, 0, false},
		{"v6.8", 0, 0, false},
		{"-6.8", 0, 0, false},
		{"+6.8", 0, 0, false},
		{"6.-8", 0, 0, false},
		{"6.x", 0, 0, false},
		{"6-8", 0, 0, false},
		{"9999999.1", 0, 0, false},
		{"6.9999999", 0, 0, false},
	} {
		v, ok := kernelrel.Parse(tc.rel)
		if ok != tc.ok || (ok && (v.Major != tc.major || v.Minor != tc.minor)) {
			t.Errorf("Parse(%q) = %v, %v; want %d.%d, %v", tc.rel, v, ok, tc.major, tc.minor, tc.ok)
		}
	}
}

func TestAtLeastFloor(t *testing.T) {
	floor := kernelrel.Floor()
	for rel, want := range map[string]bool{
		"6.8.0-55-generic":       true,
		"6.8":                    true,
		"6.12.9-200.fc41.x86_64": true,
		"7.0.0":                  true,
		"6.7.12":                 false,
		"6.1.0-28-amd64":         false,
		"5.14.0-503.el9.x86_64":  false,
		"5.15.0-125-generic":     false,
		"4.18.0-553.el8_10":      false,
	} {
		v, ok := kernelrel.Parse(rel)
		if !ok {
			t.Fatalf("Parse(%q) failed", rel)
		}
		if got := v.AtLeast(floor); got != want {
			t.Errorf("%q AtLeast %v = %v, want %v", rel, floor, got, want)
		}
	}
}
