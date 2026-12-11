//go:build linux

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

package server

import (
	"math"

	"golang.org/x/sys/unix"
)

// totalMemMiB is the host's total memory in MiB (sysinfo), 0 when it cannot
// be read.
func totalMemMiB() int64 {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return 0
	}
	unit := uint64(si.Unit)
	if unit == 0 {
		unit = 1
	}
	mib := uint64(si.Totalram) * unit >> 20
	if mib > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(mib) // #nosec G115 -- bounded above
}
