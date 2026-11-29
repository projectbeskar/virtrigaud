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

// TestReleaseBuildHasNoPoolAdministration: a release build's pool command
// does nothing: exit 1 with a message naming the development build.
func TestReleaseBuildHasNoPoolAdministration(t *testing.T) {
	for _, args := range [][]string{{"pool"}, {"pool", "status"}, {"pool", "register", "--name=a", "--path=/srv/a"}} {
		var stdout, stderr bytes.Buffer
		if code := realMain(args, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "development builds") {
			t.Errorf("%v: exit %d\n%s", args, code, stderr.String())
		}
	}
}
