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

package server

import (
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/anchor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/sysdbus"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/peercred"
)

// MaxProcs is every helper role's GOMAXPROCS, set at start whatever the
// environment says. With it the helper's threads stay bounded on any CPU
// count: at most MaxProcs running Go code, the system monitor, the garbage
// collector's workers (at most MaxProcs), and one thread per connection
// blocked in a system call (role.MaxConnections). Each unit's TasksMax is
// sized from that bound with a margin (ThreadBound).
const MaxProcs = 2

// ThreadBound is the most threads a helper process needs: MaxProcs, the
// system monitor, MaxProcs collector workers and one per connection.
const ThreadBound = MaxProcs + 1 + MaxProcs + role.MaxConnections

// HostPath is a host path a role opens by default. "<pid>" stands for any
// process's directory under /proc.
type HostPath struct {
	// Path is the absolute path (a prefix for a directory tree).
	Path string
	// Write: the role writes or creates under it.
	Write bool
	// OtherProcesses: the path is another user's process's /proc entry.
	OtherProcesses bool
	// Connect: the path is a socket the role connects to.
	Connect bool
	// List: the role lists the directory itself; it covers no path below
	// it.
	List bool
}

// scopeDevices are the only devices the VM scope's processes may open (its
// DeviceAllow=, with DevicePolicy=closed): the KVM device for the VMMs and
// the basic pseudo devices (systemd's closed policy adds the same ones
// itself). No role opens them: the scope role asks systemd for the rules,
// which is why they live here, beside the host path table, and not in it.
var scopeDevices = []sysdbus.DeviceAllowEntry{
	{Path: "/dev/kvm", Rights: "rw"}, {Path: "/dev/null", Rights: "rw"}, {Path: "/dev/zero", Rights: "rw"},
	{Path: "/dev/full", Rights: "rw"}, {Path: "/dev/random", Rights: "rw"}, {Path: "/dev/urandom", Rights: "rw"},
}

// The process directory placeholder of HostPath.
const procPID = "/proc/<pid>"

// RoleHostPaths lists every host path role r opens by default, for the test
// that checks each one against the role's unit sandbox. A second test scans
// the helper packages' source for absolute host path literals and fails on
// any this table does not cover, so a new path cannot be forgotten here.
func RoleHostPaths(r role.Role) []HostPath {
	// Every role checks its peer: the agent's unit cgroup directory and,
	// without pidfd cgroup ids, the agent's /proc entry.
	common := []HostPath{
		{Path: peercred.DefaultCgroup + "/system.slice"},
		{Path: procPID + "/cgroup", OtherProcesses: true},
		{Path: procPID + "/status", OtherProcesses: true},
		{Path: procPID + "/stat", OtherProcesses: true},
		{Path: "/proc/self/status"},
		// The capability self-check reads every thread's status.
		{Path: "/proc/self/task"},
		// The peer label check looks for an enabled SELinux.
		{Path: SELinuxEnforcePath},
	}
	switch r {
	case role.Scope:
		return append(common,
			HostPath{Path: BootIDPath},
			HostPath{Path: defaultMountInfo},
			HostPath{Path: sysdbus.PrivateSocket, Connect: true},
			HostPath{Path: layout.SliceDir, Write: true},
			HostPath{Path: anchor.SelfExe},
		)
	case role.VMM:
		return append(common,
			HostPath{Path: layout.ScopeDir, Write: true},
			HostPath{Path: "/proc/self/fd"},
			// The VMM scan lists every process.
			HostPath{Path: defaultProc, OtherProcesses: true, List: true},
			// SPAWN: the launcher, the workload's standard input, the
			// readiness sample of every thread, the cgroup and the
			// limits, and the helper's own executable (a change on disk
			// makes it restart).
			HostPath{Path: LauncherPath},
			HostPath{Path: devNull},
			HostPath{Path: procPID + "/task", OtherProcesses: true},
			HostPath{Path: procPID + "/limits", OtherProcesses: true},
			HostPath{Path: anchor.SelfExe},
			// A released slot is swept from the unit's private /tmp and
			// /dev/shm.
			HostPath{Path: sweepTmp, Write: true},
			HostPath{Path: sweepShm, Write: true},
			// VM leaves: the uid record, and the host checks at start (the
			// KVM device's owner, the local accounts).
			HostPath{Path: DefaultStateDir, Write: true},
			HostPath{Path: DefaultKVMDevice},
			HostPath{Path: DefaultPasswdPath},
			HostPath{Path: DefaultGroupPath},
		)
	}
	return common
}
