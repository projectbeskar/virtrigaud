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

// Package kernelrel reads the major and minor version from a Linux kernel
// release string and holds the oldest kernel release the per-host agent runs
// on. The host checks (which refuse to start or enrol below the floor) and the
// inventory's feature probes (which infer a feature from the release) share
// this one parser.
package kernelrel

import (
	"fmt"
	"strings"
)

// AgentFloor is the oldest Linux kernel release ("major.minor") the per-host
// agent supports. The agent refuses to start or enrol on an older kernel.
// It is the one place the floor is written down.
const AgentFloor = "6.8"

// Version is a kernel release's major and minor version.
type Version struct {
	// Major is the major version (the 6 of "6.8.0-55-generic").
	Major int
	// Minor is the minor version (the 8 of "6.8.0-55-generic").
	Minor int
}

// String returns "major.minor".
func (v Version) String() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// AtLeast reports whether v is want or newer.
func (v Version) AtLeast(want Version) bool {
	return v.Major > want.Major || (v.Major == want.Major && v.Minor >= want.Minor)
}

// Parse reads "major.minor" from a kernel release such as "6.8.0-55-generic",
// "6.12.9-200.fc41.x86_64", "5.14.0-503.el9.x86_64" or "6.15-rc2". The major
// version is the digits before the first dot; the minor version is the
// leading digits after it (a distribution or pre-release suffix that follows
// them is ignored). Surrounding white space (a release read from /proc ends
// in a newline) is ignored. ok is false when either number is missing, is
// signed, or is implausibly long.
func Parse(rel string) (v Version, ok bool) {
	major, rest, ok := leadingNumber(strings.TrimSpace(rel))
	if !ok || !strings.HasPrefix(rest, ".") {
		return Version{}, false
	}
	minor, _, ok := leadingNumber(rest[1:])
	if !ok {
		return Version{}, false
	}
	return Version{Major: major, Minor: minor}, true
}

// Floor returns AgentFloor as a Version.
func Floor() Version {
	v, _ := Parse(AgentFloor) // a well-formed constant: TestFloor pins it
	return v
}

// maxDigits bounds a version number, so that its value always fits an int.
const maxDigits = 6

// leadingNumber reads the decimal digits at the start of s (at least one, at
// most maxDigits) and returns their value and the rest of s.
func leadingNumber(s string) (n int, rest string, ok bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		if i == maxDigits {
			return 0, "", false
		}
		n = n*10 + int(s[i]-'0')
		i++
	}
	if i == 0 {
		return 0, "", false
	}
	return n, s[i:], true
}
