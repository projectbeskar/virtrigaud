//go:build virtrigaud_dev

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
	"os"
	"testing"
)

// TestPidRefAliveWithoutSignalRight: a pinned process the caller may not
// signal (here pid 1, for a caller that is not root; the scope helper's
// anchor, for the helper, which holds no CAP_KILL) is alive, not gone.
func TestPidRefAliveWithoutSignalRight(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may signal pid 1")
	}
	r, err := openPidRef(1)
	if err != nil {
		t.Skipf("no pidfd of pid 1: %v", err)
	}
	defer func() { _ = r.Close() }()
	if !r.Alive() {
		t.Error("pid 1 is not alive to a caller that may not signal it")
	}
}
