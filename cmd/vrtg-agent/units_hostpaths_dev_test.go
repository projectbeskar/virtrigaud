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

package main

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
)

// sandbox is the part of a helper unit that decides which host paths the
// role can reach.
type sandbox struct {
	procSubset, protectProc string
	protectCgroups          bool
	privateTmp              bool
	readWrite               []string
	tmpfs                   []string
	bound                   []string
}

func sandboxOf(u unit) sandbox {
	s := u["Service"]
	first := func(k string) string {
		if v := s[k]; len(v) > 0 {
			return v[len(v)-1]
		}
		return ""
	}
	words := func(k string) []string {
		var out []string
		for _, v := range s[k] {
			for _, w := range strings.Fields(v) {
				out = append(out, strings.TrimPrefix(strings.TrimSuffix(w, ":ro"), "-"))
			}
		}
		return out
	}
	// StateDirectory= names directories below /var/lib that systemd
	// creates and keeps writable under ProtectSystem=strict.
	rw := words("ReadWritePaths")
	for _, d := range words("StateDirectory") {
		rw = append(rw, "/var/lib/"+d)
	}
	return sandbox{
		procSubset: first("ProcSubset"), protectProc: first("ProtectProc"), protectCgroups: first("ProtectControlGroups") == "yes",
		privateTmp: first("PrivateTmp") == "yes",
		readWrite:  rw, tmpfs: words("TemporaryFileSystem"), bound: append(words("BindReadOnlyPaths"), words("BindPaths")...),
	}
}

// under reports whether path is p or below it.
func under(path, p string) bool {
	return path == p || strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/")
}

func anyUnder(path string, ps []string) bool {
	for _, p := range ps {
		if under(path, p) {
			return true
		}
	}
	return false
}

// sandboxProblems lists the host paths a sandbox hides from, or makes
// read-only for, a role that needs them.
func sandboxProblems(paths []server.HostPath, sb sandbox) []string {
	var out []string
	for _, hp := range paths {
		p := hp.Path
		if rest, ok := strings.CutPrefix(p, "/proc/"); ok {
			top, _, _ := strings.Cut(rest, "/")
			pidOnly := top == "<pid>" || top == "self" || top == "thread-self" || strings.Trim(top, "0123456789") == ""
			if !pidOnly && sb.procSubset == "pid" {
				out = append(out, fmt.Sprintf("%s: hidden by ProcSubset=pid", p))
			}
			if hp.OtherProcesses && sb.protectProc != "" && sb.protectProc != "default" {
				out = append(out, fmt.Sprintf("%s: other users' processes hidden by ProtectProc=%s", p, sb.protectProc))
			}
		}
		if anyUnder(p, sb.tmpfs) && !anyUnder(p, sb.bound) {
			out = append(out, fmt.Sprintf("%s: hidden by TemporaryFileSystem=", p))
		}
		// ProtectSystem=strict leaves the API file systems under /dev
		// writable, and PrivateTmp= gives the unit its own writable /tmp
		// and /var/tmp.
		writable := anyUnder(p, sb.readWrite) || under(p, "/dev") || (sb.privateTmp && anyUnder(p, []string{"/tmp", "/var/tmp"}))
		if hp.Write && !writable {
			why := "ProtectSystem=strict"
			if sb.protectCgroups && under(p, "/sys/fs/cgroup") {
				why = "ProtectControlGroups=yes"
			}
			out = append(out, fmt.Sprintf("%s: written, but read-only under %s without ReadWritePaths=", p, why))
		}
	}
	return out
}

// TestHelperHostPathsInSandbox: every host path a helper role opens by
// default is reachable, with the access it needs, inside that role's unit:
// a unit change that would hide one fails here, not on a host.
func TestHelperHostPathsInSandbox(t *testing.T) {
	for _, r := range role.All() {
		name := "vrtg-helper-" + r.String() + ".service"
		paths := server.RoleHostPaths(r)
		if len(paths) == 0 {
			t.Fatalf("%s: no host paths listed", r)
		}
		for _, p := range sandboxProblems(paths, sandboxOf(parseUnit(t, name))) {
			t.Errorf("%s: %s", name, p)
		}
	}
}

// TestSandboxStateDirectory: a StateDirectory= is writable, another
// directory below /var/lib is not.
func TestSandboxStateDirectory(t *testing.T) {
	sb := sandboxOf(unit{"Service": {"StateDirectory": {"virtrigaud-helper-vmm"}}})
	if p := sandboxProblems([]server.HostPath{{Path: "/var/lib/virtrigaud-helper-vmm", Write: true}}, sb); len(p) != 0 {
		t.Errorf("the state directory: %v", p)
	}
	if p := sandboxProblems([]server.HostPath{{Path: "/var/lib/other", Write: true}}, sb); len(p) != 1 {
		t.Errorf("another directory: %v", p)
	}
}

// TestSandboxProblems: the checker itself notices each kind of mismatch.
func TestSandboxProblems(t *testing.T) {
	paths := []server.HostPath{
		{Path: server.BootIDPath},
		{Path: "/proc/<pid>/status", OtherProcesses: true},
		{Path: "/run/systemd/private", Connect: true},
		{Path: "/sys/fs/cgroup/vrtg.slice", Write: true},
		{Path: "/proc/self/mountinfo"},
		{Path: "/tmp", Write: true},
	}
	ok := sandbox{procSubset: "all", protectProc: "default", protectCgroups: true, readWrite: []string{"/sys/fs/cgroup/vrtg.slice"}, privateTmp: true}
	if p := sandboxProblems(paths, ok); len(p) != 0 {
		t.Errorf("a fitting sandbox: %v", p)
	}
	for name, sb := range map[string]sandbox{
		"ProcSubset=pid":        {procSubset: "pid", protectProc: "default", protectCgroups: true, readWrite: ok.readWrite, privateTmp: true},
		"ProtectProc":           {procSubset: "all", protectProc: "invisible", protectCgroups: true, readWrite: ok.readWrite, privateTmp: true},
		"read-only cgroups":     {procSubset: "all", protectProc: "default", protectCgroups: true, privateTmp: true},
		"/run hidden":           {procSubset: "all", protectProc: "default", protectCgroups: true, readWrite: ok.readWrite, tmpfs: []string{"/run"}, privateTmp: true},
		"/run hidden but bound": {procSubset: "all", protectProc: "default", protectCgroups: true, readWrite: ok.readWrite, tmpfs: []string{"/run"}, bound: []string{"/run/systemd/notify"}, privateTmp: true},
		"/tmp shared":           {procSubset: "all", protectProc: "default", protectCgroups: true, readWrite: ok.readWrite},
	} {
		if p := sandboxProblems(paths, sb); len(p) != 1 {
			t.Errorf("%s: %d problems %v, want 1", name, len(p), p)
		}
	}
}

// anchorThreads is the margin for the anchor (a Go process on one
// GOMAXPROCS) while it runs in the scope helper's cgroup, and for the
// probes' throwaway anchors, started one at a time.
const anchorThreads = 8

// tasksMargin is the stated headroom above the helper's thread bound.
const tasksMargin = 4

// TestHelperTasksMax: each helper unit's TasksMax holds the helper's thread
// bound (GOMAXPROCS bounded at start) plus a margin, and for the scope role
// the anchor's threads too.
func TestHelperTasksMax(t *testing.T) {
	for _, r := range role.All() {
		name := "vrtg-helper-" + r.String() + ".service"
		got, err := strconv.Atoi(parseUnit(t, name).one(t, "Service", "TasksMax"))
		if err != nil {
			t.Fatalf("%s: TasksMax: %v", name, err)
		}
		want := server.ThreadBound + tasksMargin
		if r == role.Scope {
			want += anchorThreads
		}
		if got < want {
			t.Errorf("%s: TasksMax=%d below the bound %d (threads %d + margin)", name, got, want, server.ThreadBound)
		}
	}
	if server.MaxProcs < 2 || server.MaxProcs > 4 {
		t.Errorf("MaxProcs %d", server.MaxProcs)
	}
}
