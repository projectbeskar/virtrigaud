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

package role

import (
	"testing"
	"time"
)

// TestIdleExitOnlyFS: only the fs role exits when idle, after a bounded
// period; the scope role (the anchor's lifeline) and the vmm role (the
// workloads' parent) never do.
func TestIdleExitOnlyFS(t *testing.T) {
	for _, r := range []Role{Scope, VMM, Unknown} {
		if d := IdleExit(r); d != 0 {
			t.Errorf("%s idles out after %s; it must never", r, d)
		}
	}
	if d := IdleExit(FS); d < 30*time.Second || d > 2*time.Minute {
		t.Errorf("fs idles out after %s, want between 30 s and 2 min", d)
	}
}
