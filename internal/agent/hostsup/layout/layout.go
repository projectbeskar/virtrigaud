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

// Package layout is the cgroup layout of the VM scope (development builds
// only, through its users): the names of the slice, the scope and its
// directories, the grammars of leaf names, the only paths a helper may
// address under the scope, and the only control files it may write.
//
//	/sys/fs/cgroup/vrtg.slice/              static slice unit
//	└── vrtg-vms.scope/                     transient scope, delegated
//	    ├── anchor/                         the anchor process
//	    ├── helpers/<op32>/                 one leaf per helper operation
//	    └── vms/<vm-uid>/                   one leaf per VM (later)
//
// Every cgroup write and every clone into a cgroup that a helper performs
// is addressed through LeafPath (a leaf of a kind, by a name checked against
// the kind's grammar) or one of the fixed scope directories; nothing else
// can be named. The package is pure data and string checks, shared by the
// helpers and the agent.
package layout

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Names of the slice, the scope and the scope's directories.
const (
	// CgroupRoot is the cgroup v2 mount.
	CgroupRoot = "/sys/fs/cgroup"
	// SliceUnit is the static slice that holds the scope and the helpers.
	SliceUnit = "vrtg.slice"
	// ScopeUnit is the transient VM scope.
	ScopeUnit = "vrtg-vms.scope"
	// SliceDir is the slice's cgroup directory.
	SliceDir = CgroupRoot + "/" + SliceUnit
	// ScopeDir is the scope's cgroup directory.
	ScopeDir = SliceDir + "/" + ScopeUnit
	// ScopeCgroupPath is the scope's cgroup path as systemd reports it.
	ScopeCgroupPath = "/" + SliceUnit + "/" + ScopeUnit
	// AnchorDir holds the anchor process.
	AnchorDir = "anchor"
	// HelpersDir holds the helper leaves.
	HelpersDir = "helpers"
	// VMsDir holds the VM leaves.
	VMsDir = "vms"
)

// Control files.
const (
	// FileProcs lists the processes of a cgroup.
	FileProcs = "cgroup.procs"
	// FileEvents holds the populated and frozen state.
	FileEvents = "cgroup.events"
	// FileKill kills every process of the cgroup and below.
	FileKill = "cgroup.kill"
	// FileSubtreeControl enables controllers for the children.
	FileSubtreeControl = "cgroup.subtree_control"
	// FileControllers lists the controllers available to the cgroup.
	FileControllers = "cgroup.controllers"
	// FileMaxDescendants bounds the number of descendant cgroups.
	FileMaxDescendants = "cgroup.max.descendants"
	// FileMemoryMax is the memory limit.
	FileMemoryMax = "memory.max"
	// FilePidsMax is the process limit.
	FilePidsMax = "pids.max"
	// FileCPUWeight is the CPU weight.
	FileCPUWeight = "cpu.weight"
	// FileCPUMax is the CPU bandwidth limit ("<quota> <period>").
	FileCPUMax = "cpu.max"
	// FileMemorySwapMax is the swap limit.
	FileMemorySwapMax = "memory.swap.max"
)

// writable is the allow-list of control files a helper writes.
var writable = map[string]bool{
	FileProcs: true, FileKill: true, FileSubtreeControl: true, FileMaxDescendants: true,
	FileMemoryMax: true, FilePidsMax: true, FileCPUWeight: true, FileCPUMax: true, FileMemorySwapMax: true,
}

// readable is the allow-list of control files a helper or the agent reads.
var readable = map[string]bool{
	FileProcs: true, FileEvents: true, FileSubtreeControl: true, FileControllers: true,
	FileMaxDescendants: true, FileMemoryMax: true, FilePidsMax: true, FileCPUWeight: true, FileCPUMax: true,
	FileMemorySwapMax: true,
}

// Writable reports whether a helper may write the control file name.
func Writable(name string) bool { return writable[name] }

// scopeWritable are the control files the scope role writes: moving the
// anchor, controllers, descendant bounds, the scope root's kill of a lone
// anchor, and the memory budget of every VM together (vms/memory.max).
var scopeWritable = map[string]bool{FileProcs: true, FileSubtreeControl: true, FileMaxDescendants: true, FileKill: true,
	FileMemoryMax: true}

// vmmWritable are the control files the vmm role writes: a leaf's kill and
// limits, and its cgroup.procs, to move a launcher it started into the leaf
// before letting it run.
var vmmWritable = map[string]bool{FileProcs: true, FileKill: true, FileMemoryMax: true, FilePidsMax: true, FileCPUWeight: true,
	FileCPUMax: true, FileMemorySwapMax: true}

// ScopeWritable reports whether the scope role may write name.
func ScopeWritable(name string) bool { return scopeWritable[name] && writable[name] }

// VMMWritable reports whether the vmm role may write name.
func VMMWritable(name string) bool { return vmmWritable[name] && writable[name] }

// Readable reports whether the control file name may be read.
func Readable(name string) bool { return readable[name] }

// Kind is a leaf kind.
type Kind uint8

// The leaf kinds.
const (
	// KindUnknown is no kind.
	KindUnknown Kind = iota
	// KindHelper is a helper operation's leaf, under helpers/.
	KindHelper
	// KindVM is a VM's leaf, under vms/.
	KindVM
)

// String names the kind.
func (k Kind) String() string {
	switch k {
	case KindHelper:
		return "helper"
	case KindVM:
		return "vm"
	}
	return "unknown"
}

// Leaf name grammars.
var (
	// helperName is an operation id in lower-case hex.
	helperName = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// vmName is a VM uid.
	vmName = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)
)

// ErrName is wrapped by every refusal of a leaf name or kind.
var ErrName = errors.New("not a leaf name of its kind")

// Parent returns the scope directory that holds the leaves of kind k.
func Parent(k Kind) (string, error) {
	switch k {
	case KindHelper:
		return HelpersDir, nil
	case KindVM:
		return VMsDir, nil
	}
	return "", fmt.Errorf("%w: kind %d", ErrName, k)
}

// ValidName reports whether name is a leaf name of kind k.
func ValidName(k Kind, name string) bool {
	switch k {
	case KindHelper:
		return helperName.MatchString(name)
	case KindVM:
		return vmName.MatchString(name)
	}
	return false
}

// LeafPath returns the scope directory and the leaf name of a leaf of kind
// k: ("helpers", name) or ("vms", name). It is the only way a helper names a
// leaf; any other kind, or a name outside the kind's grammar, is refused.
// The name never holds a slash or a dot, so it cannot leave its parent.
func LeafPath(k Kind, name string) (parent, leaf string, err error) {
	parent, err = Parent(k)
	if err != nil {
		return "", "", err
	}
	if !ValidName(k, name) {
		return "", "", fmt.Errorf("%w: %q is not a %s leaf name", ErrName, name, k)
	}
	return parent, name, nil
}

// HelperLeafName returns the leaf name of an operation id: 32 lower-case hex
// digits. Any other length is refused.
func HelperLeafName(opID []byte) (string, error) {
	if len(opID) != 16 {
		return "", fmt.Errorf("%w: an operation id is 16 bytes, not %d", ErrName, len(opID))
	}
	return fmt.Sprintf("%x", opID), nil
}

// EscapePath returns the systemd unit name prefix of an absolute path, as
// systemd-escape --path does: the root is "-"; otherwise slashes are trimmed
// at both ends, runs of slashes collapse, inner slashes become "-", and
// every byte other than ASCII letters, digits, ":", "_" and "." (and a
// leading ".") is written as \xNN.
func EscapePath(path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return "-"
	}
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte('-')
		}
		for j := 0; j < len(p); j++ {
			c := p[j]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ':' || c == '_' ||
				(c == '.' && (i > 0 || j > 0)) {
				b.WriteByte(c)
				continue
			}
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// MountUnit returns the mount unit name of an absolute mount point, or ""
// for the root file system, which is always mounted.
func MountUnit(path string) string {
	e := EscapePath(path)
	if e == "-" {
		return ""
	}
	return e + ".mount"
}
