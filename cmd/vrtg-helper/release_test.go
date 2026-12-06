//go:build !virtrigaud_dev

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

package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestReleaseBuildRefusesHelper: a release build of the helper does
// nothing: every command, and none, exits 1 with a message naming the
// development build.
func TestReleaseBuildRefusesHelper(t *testing.T) {
	for _, args := range [][]string{nil, {"serve"}, {"serve", "--role=vmm"}, {"serve", "--role=scope", "--config=/etc/virtrigaud/helper.json"}, {"version"}, {"help"}, {"anchor"}} {
		var stdout, stderr bytes.Buffer
		code := realMain(args, &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "available only in development builds") || stdout.Len() != 0 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout.String(), stderr.String())
		}
	}
}
