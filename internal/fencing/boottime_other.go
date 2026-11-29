//go:build !linux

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

package fencing

import "time"

// bootNow has no CLOCK_BOOTTIME outside Linux: it reports no reading, so the
// term-local guard treats every term as expired and nothing is written (the
// manager runs on Linux; this keeps other platforms compiling, fail closed).
func bootNow() (time.Duration, bool) { return 0, false }
