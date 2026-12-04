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

package check_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGuestScriptsRefuseOutsideADisposableVM reads (never runs) the guest
// scripts: each says at its top that it runs only inside a disposable test
// VM, and calls guard (which refuses without VRTG_DISPOSABLE_GUEST=1, or as
// another user than root) before any command that could touch a device.
func TestGuestScriptsRefuseOutsideADisposableVM(t *testing.T) {
	scripts, err := filepath.Glob(filepath.Join("..", "guest", "*.sh"))
	if err != nil || len(scripts) < 5 {
		t.Fatalf("guest scripts %v: %v", scripts, err)
	}
	for _, s := range scripts {
		raw, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		head := text
		if len(head) > 1200 {
			head = head[:1200]
		}
		if !strings.Contains(head, "DISPOSABLE TEST VM") || !strings.Contains(head, "NEVER ON A SHARED HOST") {
			t.Errorf("%s: no disposable-VM warning at its top", s)
		}
		if filepath.Base(s) == "common.sh" {
			if !strings.Contains(text, `"${VRTG_DISPOSABLE_GUEST:-}" != 1`) || !strings.Contains(text, `"$(id -u)" != 0`) ||
				!strings.Contains(text, "systemd-detect-virt --vm -q") || !strings.Contains(text, "/etc/vrtg-disposable-guest") {
				t.Errorf("%s: guard does not check VRTG_DISPOSABLE_GUEST=1, root, a VM and the marker file", s)
			}
			continue
		}
		// The first two commands: source common.sh, then guard.
		var cmds []string
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			cmds = append(cmds, line)
			if len(cmds) == 2 {
				break
			}
		}
		if len(cmds) != 2 || !strings.HasSuffix(cmds[0], `/common.sh"`) || cmds[1] != "guard" {
			t.Errorf("%s: starts with %q, want the common.sh source then guard", s, cmds)
		}
	}
}

// TestGuestWritesAsTheAgentUserOnlyWhereItMay: the workload and the checker
// run as the agent user; every path they are told to write (-out, -results)
// must be one the scripts give that user: the workload's record goes under
// $W (chowned to the user) and root moves it, the results file is chowned
// before the checks run.
func TestGuestWritesAsTheAgentUserOnlyWhereItMay(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "guest", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	rec := read("record.sh")
	if !strings.Contains(rec, `-out "$W/record.json"`) || !strings.Contains(rec, `chown "$VRTG_USER": "$W"`) ||
		!strings.Contains(rec, `mv "$W/record.json" "$OUT/record.json"`) {
		t.Error("record.sh: the workload must write its record under the user-owned $W, and root must move it")
	}
	if strings.Contains(rec, `-out "$OUT/`) {
		t.Error("record.sh: the workload (agent user) is told to write into root-owned OUT")
	}
	rep := read("replay.sh")
	if !strings.Contains(rep, `chown "$VRTG_USER": "$RESULTS"`) || !strings.Contains(rep, `-results "$RESULTS"`) {
		t.Error("replay.sh: the results file must be chowned to the agent user before the checks")
	}
}
