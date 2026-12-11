//go:build virtrigaud_dev && linux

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

package binding

import (
	"fmt"
	"os"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// TestMain runs the whole package's tests twice: with openat2 resolving every
// path, then with the component walk resolving every path (the resolver the
// packaged unit gets from its seccomp filter). A failure in either run fails
// the package.
func TestMain(m *testing.M) {
	if code := m.Run(); code != 0 {
		os.Exit(code)
	}
	fsx.ForceWalk(true)
	fmt.Fprintln(os.Stderr, "binding: running the whole suite again with the component walk")
	os.Exit(m.Run())
}
