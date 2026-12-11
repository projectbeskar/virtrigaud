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
	"runtime"
)

// HostCapacity reports the host's schedulable capacity as GetHostInfo
// defines it: its logical CPUs (those the agent may run on) and its total
// memory in MiB (0 where it cannot be read), before overcommit and before
// subtracting VMs.
func HostCapacity() (int32, int64) {
	cpus := runtime.NumCPU()
	if cpus > math.MaxInt32 {
		cpus = math.MaxInt32
	}
	return int32(cpus), totalMemMiB() // #nosec G115 -- bounded above
}
