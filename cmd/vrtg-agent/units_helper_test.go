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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The host helper units (development builds only).
const (
	helperBinary  = "/usr/lib/virtrigaud/vrtg-helper"
	helperSlice   = "vrtg.slice"
	helperSockDir = "/run/virtrigaud-helper"
	// helperDenyList is the system call deny list of every helper role:
	// calls the roles' capabilities would make dangerous (open_by_handle_at
	// with CAP_DAC_READ_SEARCH opens any inode past the mount namespace),
	// denied by name whatever the groups contain on a systemd version.
	helperDenyList = "~open_by_handle_at name_to_handle_at @mount @debug ptrace process_vm_readv process_vm_writev kcmp pidfd_getfd bpf perf_event_open @swap @reboot @module @raw-io kexec_load kexec_file_load"
)

// helperRoles are the host helper roles.
var helperRoles = []string{"scope", "vmm", "fs"}

// helperServiceUnits are the host helper service units.
var helperServiceUnits = []string{"vrtg-helper-scope.service", "vrtg-helper-vmm.service", "vrtg-helper-fs.service"}

// devOnlyHeader checks that a unit file says, in its header comment and its
// Description, that it is for development builds only.
func devOnlyHeader(t *testing.T, name string, u unit) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(unitDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.SplitN(string(b), "[Unit]", 2)[0], "Development builds only") &&
		!strings.Contains(strings.SplitN(string(b), "[Unit]", 2)[0], "Development\n# builds only") {
		t.Errorf("%s: the header does not say development builds only", name)
	}
	if !strings.Contains(u.one(t, "Unit", "Description"), "(development builds only)") {
		t.Errorf("%s: Description = %q", name, u.one(t, "Unit", "Description"))
	}
}

// TestHelperUnitProperties: each helper role's unit has exactly the
// designed sandbox: root with the role's bounding set and nothing ambient,
// no new privileges, notify with a bounded restart, journald's rate limit
// kept (not 0, so a flood cannot rotate the audit out), the named deny list
// of dangerous calls, the cut-off from PID 1 (/run hidden) on vmm and fs and
// not on scope (the only role that talks to systemd), and its slice.
func TestHelperUnitProperties(t *testing.T) {
	common := map[string]string{
		"Type": "notify", "NotifyAccess": "main", "Slice": helperSlice, "RestartSec": "2",
		"RestartPreventExitStatus": "2", "NoNewPrivileges": "yes", "AmbientCapabilities": "", "ProtectSystem": "strict",
		"ProtectHome": "yes", "PrivateTmp": "yes", "PrivateDevices": "yes", "PrivateNetwork": "yes", "PrivateIPC": "yes",
		"ProtectKernelTunables": "yes", "ProtectKernelModules": "yes", "ProtectKernelLogs": "yes", "ProtectClock": "yes",
		"ProtectHostname": "yes", "ProtectControlGroups": "yes", "RestrictNamespaces": "yes", "RestrictRealtime": "yes",
		"RestrictSUIDSGID": "yes", "LockPersonality": "yes", "MemoryDenyWriteExecute": "yes", "RestrictAddressFamilies": "AF_UNIX",
		"SystemCallArchitectures": "native", "SystemCallErrorNumber": "EPERM", "LimitCORE": "0", "UMask": "0077",
		"LogRateLimitIntervalSec": "30s", "LogRateLimitBurst": "20000",
	}
	perRole := map[string]map[string]string{
		"scope": {"Restart": "always", "CapabilityBoundingSet": "CAP_SETUID CAP_SETGID", "ReadWritePaths": "/sys/fs/cgroup/vrtg.slice",
			"ProtectProc": "default", "ProcSubset": "all", "TasksMax": "40", "MemoryMax": "64M"},
		"vmm": {"Restart": "always", "CapabilityBoundingSet": "CAP_SETUID CAP_SETGID CAP_SETPCAP", "ReadWritePaths": "/sys/fs/cgroup/vrtg.slice",
			"ProtectProc": "default", "ProcSubset": "all", "TasksMax": "64", "MemoryMax": "128M",
			"TemporaryFileSystem": "/run:ro", "BindReadOnlyPaths": "/run/systemd/notify -/dev/kvm",
			"StateDirectory": "virtrigaud-helper-vmm", "StateDirectoryMode": "0700"},
		// The fs role exits with status 0 when idle; socket activation,
		// not a restart, starts it again.
		"fs": {"Restart": "on-failure", "CapabilityBoundingSet": "CAP_SYS_ADMIN CAP_FOWNER CAP_DAC_READ_SEARCH",
			"ProtectProc": "default", "ProcSubset": "pid", "TasksMax": "32", "MemoryMax": "64M",
			"TemporaryFileSystem": "/run:ro", "BindReadOnlyPaths": "/run/systemd/notify"},
	}
	allow := map[string][]string{
		"scope": {"@system-service"},
		"vmm": {"@system-service", "setgroups setresuid setresgid capset prctl close_range execveat seccomp " +
			"landlock_create_ruleset landlock_add_rule landlock_restrict_self"},
		"fs": {"@system-service", "quotactl quotactl_fd"},
	}
	for _, r := range helperRoles {
		name := "vrtg-helper-" + r + ".service"
		u := parseUnit(t, name)
		devOnlyHeader(t, name, u)
		for key, want := range common {
			if got := u.one(t, "Service", key); got != want {
				t.Errorf("%s: [Service] %s = %q, want %q", name, key, got, want)
			}
		}
		for key, want := range perRole[r] {
			if got := u.one(t, "Service", key); got != want {
				t.Errorf("%s: [Service] %s = %q, want %q", name, key, got, want)
			}
		}
		if got := u.one(t, "Service", "ExecStart"); got != helperBinary+" serve --role="+r {
			t.Errorf("%s: ExecStart = %q", name, got)
		}
		// The cut-off from PID 1 (and the cgroup write path) only where
		// the table has it: scope keeps /run, the only role that must
		// reach systemd.
		for _, key := range []string{"TemporaryFileSystem", "BindReadOnlyPaths", "ReadWritePaths", "InaccessiblePaths"} {
			if _, want := perRole[r][key]; !want {
				if v, ok := u["Service"][key]; ok {
					t.Errorf("%s: [Service] %s = %v is set", name, key, v)
				}
			}
		}
		// The allow list, then the deny list last: a later allow line
		// would add a denied call back. The vmm role's list has no clone3:
		// RestrictNamespaces=yes answers ENOSYS to it whatever the list
		// says, and the launcher starts with a plain clone, held at its gate.
		if filters := u["Service"]["SystemCallFilter"]; !slices.Equal(filters, append(slices.Clone(allow[r]), helperDenyList)) {
			t.Errorf("%s: SystemCallFilter = %q", name, filters)
		}
		for _, key := range []string{"User", "Group", "DynamicUser", "Delegate", "SecureBits", "SystemCallLog"} {
			if v, ok := u["Service"][key]; ok {
				t.Errorf("%s: [Service] %s = %v is set", name, key, v)
			}
		}
		// The fs role's idle exits and pool-mount restarts count towards
		// its start limit, so it allows more starts; every role keeps one.
		burst := "10"
		if r == "fs" {
			burst = "30"
		}
		for key, want := range map[string]string{"StartLimitIntervalSec": "300", "StartLimitBurst": burst} {
			if got := u.one(t, "Unit", key); got != want {
				t.Errorf("%s: [Unit] %s = %q, want %q", name, key, got, want)
			}
		}
		for _, dep := range []string{setupUnit, "vrtg-helper-" + r + ".socket"} {
			if !slices.Contains(u.unitNames("Unit", "Requires"), dep) || !slices.Contains(u.unitNames("Unit", "After"), dep) {
				t.Errorf("%s: does not require and start after %s", name, dep)
			}
		}
		if !slices.Contains(u.unitNames("Unit", "Before"), shutdownUnit) {
			t.Errorf("%s: not ordered before %s", name, shutdownUnit)
		}
	}
}

// TestHelperSocketProperties: each helper socket is a SOCK_SEQPACKET socket
// under the tmpfiles-made directory, root's with the agent's group, 0660,
// one service for every connection, ordered after tmpfiles.
func TestHelperSocketProperties(t *testing.T) {
	for _, r := range helperRoles {
		name := "vrtg-helper-" + r + ".socket"
		u := parseUnit(t, name)
		devOnlyHeader(t, name, u)
		for key, want := range map[string]string{
			"ListenSequentialPacket": helperSockDir + "/" + r + ".sock", "SocketUser": "root",
			"SocketGroup": "virtrigaud-agent", "SocketMode": "0660", "Accept": "no",
		} {
			if got := u.one(t, "Socket", key); got != want {
				t.Errorf("%s: [Socket] %s = %q, want %q", name, key, got, want)
			}
		}
		// systemd would make a missing parent directory root:root with
		// DirectoryMode=, which the agent could not traverse.
		for _, key := range []string{"DirectoryMode", "ListenStream", "ListenDatagram"} {
			if v, ok := u["Socket"][key]; ok {
				t.Errorf("%s: [Socket] %s = %v is set", name, key, v)
			}
		}
		if !slices.Contains(u.unitNames("Unit", "After"), "systemd-tmpfiles-setup.service") ||
			!slices.Contains(u.unitNames("Unit", "Requires"), setupUnit) {
			t.Errorf("%s: After = %v, Requires = %v", name, u["Unit"]["After"], u["Unit"]["Requires"])
		}
		if got := u.one(t, "Install", "WantedBy"); got != "sockets.target" {
			t.Errorf("%s: WantedBy = %q", name, got)
		}
	}
}

// TestVMMHelperRestartsAfterBinaryChange: the vmm helper exits with status
// 3 once its binary or launcher changed on disk; its unit restarts it on
// that status (only 2, a configuration error, is not restarted, and 3 is
// not taken for success), and its socket stays with systemd (Accept=no,
// one service for every connection), so the agent's requests queue on the
// listening socket until the new binary serves them.
func TestVMMHelperRestartsAfterBinaryChange(t *testing.T) {
	svc := parseUnit(t, "vrtg-helper-vmm.service")
	if got := svc.one(t, "Service", "Restart"); got != "always" {
		t.Errorf("Restart = %q", got)
	}
	for _, key := range []string{"RestartPreventExitStatus", "SuccessExitStatus"} {
		for _, v := range svc["Service"][key] {
			if slices.Contains(strings.Fields(v), "3") {
				t.Errorf("%s = %q holds 3: the restart status would not restart", key, v)
			}
		}
	}
	if got := parseUnit(t, "vrtg-helper-vmm.socket").one(t, "Socket", "Accept"); got != "no" {
		t.Errorf("Accept = %q", got)
	}
}

// TestTmpfilesHelperDir: the helpers' socket directory is made by tmpfiles
// as root's with the agent's group, 0750, so that the agent reaches the
// sockets and only root can place one there.
func TestTmpfilesHelperDir(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(unitDir, "virtrigaud-agent.tmpfiles.conf"))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == helperSockDir {
			found++
			if !slices.Equal(f, []string{"d", helperSockDir, "0750", "root", "virtrigaud-agent", "-"}) {
				t.Errorf("tmpfiles line %q, want d %s 0750 root virtrigaud-agent -", line, helperSockDir)
			}
		}
	}
	if found != 1 {
		t.Errorf("%d tmpfiles lines for %s, want 1", found, helperSockDir)
	}
}

// TestSliceUnit: the helpers' slice exists, development builds only.
func TestSliceUnit(t *testing.T) {
	u := parseUnit(t, helperSlice)
	devOnlyHeader(t, helperSlice, u)
	if _, ok := u["Slice"]; !ok {
		t.Error("no [Slice] section")
	}
	if got := u.one(t, "Unit", "Before"); got != "slices.target" {
		t.Errorf("Before = %q", got)
	}
}

// TestAgentWantsHelperSockets: the agent wants the three helper sockets and
// starts after them, never requires or binds to them (a helper restart must
// not restart the agent), and still holds no capability.
func TestAgentWantsHelperSockets(t *testing.T) {
	u := parseUnit(t, agentUnit)
	for _, r := range helperRoles {
		sock := "vrtg-helper-" + r + ".socket"
		if !slices.Contains(u.unitNames("Unit", "Wants"), sock) || !slices.Contains(u.unitNames("Unit", "After"), sock) {
			t.Errorf("agent: Wants = %v, After = %v, want %s in both", u["Unit"]["Wants"], u["Unit"]["After"], sock)
		}
	}
	for _, key := range []string{"Requires", "Requisite", "BindsTo", "PartOf", "Upholds"} {
		for _, n := range u.unitNames("Unit", key) {
			if strings.HasPrefix(n, "vrtg-helper") {
				t.Errorf("agent: %s=%s", key, n)
			}
		}
	}
	if u.one(t, "Service", "CapabilityBoundingSet") != "" {
		t.Error("the agent gained a capability")
	}
}

// TestHelperUnitsFailFilteredCallsWithEPERM: the helper units, like the
// agent's, fail a filtered call with EPERM, never log it, and run the
// helper from /usr/lib.
func TestHelperUnitsFailFilteredCallsWithEPERM(t *testing.T) {
	for _, name := range helperServiceUnits {
		u := parseUnit(t, name)
		if len(u["Service"]["SystemCallFilter"]) == 0 {
			t.Errorf("%s: no SystemCallFilter", name)
		}
		if got := u.one(t, "Service", "SystemCallErrorNumber"); got != "EPERM" {
			t.Errorf("%s: SystemCallErrorNumber = %q, want EPERM", name, got)
		}
		if v, ok := u["Service"]["SystemCallLog"]; ok {
			t.Errorf("%s: SystemCallLog = %v", name, v)
		}
		for _, v := range u["Service"]["ExecStart"] {
			if strings.Contains(v, "/usr/libexec/") || !strings.HasPrefix(v, helperBinary+" ") {
				t.Errorf("%s: ExecStart=%s does not run %s", name, v, helperBinary)
			}
		}
	}
}
