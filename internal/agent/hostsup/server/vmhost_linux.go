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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// The host checks of VM spawns, at the vmm helper's start. The VM uids are
// also the VMMs' primary groups and the kvm group their one supplementary
// group, so the helper refuses every VM verb on a host where:
//
//   - /dev/kvm is not the KVM character device (10:232) owned by kvmGID
//     with group read and write;
//   - kvmGID is the primary group of the agent, the signer or the anchor
//     (by the local account database: their system users' groups);
//   - a local user (by uid) or group (by gid) of the account database
//     falls inside the VM uid range: a VMM would run as, or with the group
//     of, an existing account.
//
// Only the local files are read (/etc/passwd and /etc/group): accounts a
// directory service adds (NSS) are not seen, and the operator keeps the VM
// uid range out of every such range.

// Defaults of the host checks.
const (
	// DefaultKVMDevice is the KVM device.
	DefaultKVMDevice = "/dev/kvm"
	// DefaultPasswdPath and DefaultGroupPath are the local account files.
	DefaultPasswdPath = "/etc/passwd"
	DefaultGroupPath  = "/etc/group"
	// kvmMajor and kvmMinor are the KVM device's numbers.
	kvmMajor = 10
	kvmMinor = 232
	// maxAccountFile bounds an account file read.
	maxAccountFile = 4 << 20
)

// errVMHost is wrapped by every refusal of the host checks.
var errVMHost = errors.New("this host cannot run VMMs")

// checkVMHost runs the host checks (VM leaves configured only).
func checkVMHost(o VMMOptions, cfg *config.Config) error {
	if !cfg.VMEnabled() {
		return nil
	}
	if !guard.Off(guard.VMMVMKVMDevice) {
		var st unix.Stat_t
		if err := o.statKVM(o.KVMDevice, &st); err != nil {
			return fmt.Errorf("%w: %s: %w", errVMHost, o.KVMDevice, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(st.Rdev) != kvmMajor || unix.Minor(st.Rdev) != kvmMinor {
			return fmt.Errorf("%w: %s is not the KVM device", errVMHost, o.KVMDevice)
		}
		if st.Gid != cfg.KVMGID || st.Mode&0o060 != 0o060 {
			return fmt.Errorf("%w: %s is group %d mode %#o, not group %d read-write", errVMHost, o.KVMDevice, st.Gid, st.Mode&0o777, cfg.KVMGID)
		}
	}
	if guard.Off(guard.VMMVMHostAccounts) {
		return nil
	}
	pw, err := readNoFollow(o.PasswdPath, maxAccountFile)
	if err != nil {
		return fmt.Errorf("%w: %w", errVMHost, err)
	}
	gr, err := readNoFollow(o.GroupPath, maxAccountFile)
	if err != nil {
		return fmt.Errorf("%w: %w", errVMHost, err)
	}
	service := map[uint32]string{cfg.Agent.UID: "agent", cfg.SignerUID: "signer", cfg.AnchorUID: "anchor"}
	for _, a := range accounts(pw) {
		if inRange(a.id, cfg.VMUIDs) {
			return fmt.Errorf("%w: user %q (uid %d) is inside the VM uid range", errVMHost, a.name, a.id)
		}
		if who, ok := service[a.id]; ok && a.gid == cfg.KVMGID {
			return fmt.Errorf("%w: the kvm group %d is the %s's group", errVMHost, cfg.KVMGID, who)
		}
	}
	for _, g := range accounts(gr) {
		if inRange(g.id, cfg.VMUIDs) {
			return fmt.Errorf("%w: group %q (gid %d) is inside the VM uid range", errVMHost, g.name, g.id)
		}
	}
	return nil
}

// account is one line of /etc/passwd (id: uid, gid: its group) or
// /etc/group (id: gid).
type account struct {
	name    string
	id, gid uint32
}

// accounts parses colon-separated account lines (name:x:id:...); malformed
// lines are skipped.
func accounts(b []byte) []account {
	var out []account
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		id, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			continue
		}
		a := account{name: f[0], id: uint32(id)}
		if len(f) > 3 {
			if g, err := strconv.ParseUint(f[3], 10, 32); err == nil {
				a.gid = uint32(g)
			}
		}
		out = append(out, a)
	}
	return out
}
