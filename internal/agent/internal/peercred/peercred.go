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

// Package peercred reads who is at the other end of a local UNIX socket: the
// peer's credentials, the systemd unit its process runs in and its security
// label. The host helpers use it to authenticate the agent, and the agent
// uses ServerUID to authenticate a helper.
//
// Every read fails closed: an error is returned, never a default. The unit is
// read, in order of preference, from the peer's pidfd cgroup id (no /proc
// needed), from /proc/<pid>/cgroup while a pidfd holds the process, or from
// /proc/<pid>/cgroup bracketed by two reads of the process start time. A
// unit read by /proc counts only when the process was shown to be the same
// before and after the read (Peer.PIDVerified).
package peercred

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrUnsupported is returned where the platform cannot read a peer.
var ErrUnsupported = errors.New("peer credentials are not supported on this platform")

// ErrNoUnit is returned by MatchUnit when the peer is in none of the units.
var ErrNoUnit = errors.New("the peer runs in none of the expected units")

// ErrUnverified is returned by MatchUnit when the peer's unit was read in a
// way that could not be tied to the connecting process.
var ErrUnverified = errors.New("the peer's unit could not be verified")

// Method says how a peer's unit was read.
type Method uint8

const (
	// MethodNone: the unit was not read.
	MethodNone Method = iota
	// MethodPidfdInfo: the cgroup id of the peer's pidfd (PIDFD_GET_INFO
	// with PIDFD_INFO_CGROUPID), compared with the inode of the unit's
	// cgroup directory. No /proc access.
	MethodPidfdInfo
	// MethodPidfdProc: /proc/<pid>/cgroup while a pidfd holds the process;
	// valid only when the pidfd still names that pid afterwards.
	MethodPidfdProc
	// MethodPidProc: /proc/<pid>/cgroup bracketed by two reads of the
	// process start time; valid only when both are equal.
	MethodPidProc
)

// String names the method for logs.
func (m Method) String() string {
	switch m {
	case MethodPidfdInfo:
		return "pidfd-info"
	case MethodPidfdProc:
		return "pidfd-proc"
	case MethodPidProc:
		return "pid-proc"
	}
	return "none"
}

// Peer is what was read about the process at the other end of a connection.
type Peer struct {
	// UID and GID are the peer's credentials at connect (SO_PEERCRED).
	UID, GID uint32
	// PID is the peer's process id at connect.
	PID int32
	// StartTime is the process start time in clock ticks (field 22 of
	// /proc/<pid>/stat); 0 when it could not be read, which only the
	// MethodPidfdInfo path tolerates (the value is then for audit only).
	StartTime uint64
	// CgroupID is the cgroup id of the peer's process (MethodPidfdInfo).
	CgroupID uint64
	// CgroupPath is the peer's cgroup v2 path, for example
	// "/system.slice/vrtg-agent.service" (MethodPidfdProc, MethodPidProc).
	CgroupPath string
	// Label is the peer's security label (SO_PEERSEC), empty when the host
	// has no security module that labels sockets.
	Label string
	// PIDVerified says the unit was read from the process that connected.
	PIDVerified bool
	// Method is how the unit was read.
	Method Method
}

// Reader reads the peer of a connection.
type Reader interface {
	// Peer reads the peer of c. Any failure is an error; with an error the
	// returned Peer, when not nil, carries only what was read before the
	// failure, for an audit record, never for a decision.
	Peer(c *net.UnixConn) (*Peer, error)
}

// Options locates the host's file systems.
type Options struct {
	// Proc is the proc file system root (default "/proc").
	Proc string
	// Cgroup is the cgroup v2 root (default "/sys/fs/cgroup").
	Cgroup string
}

// DefaultProc and DefaultCgroup are the default file system roots.
const (
	DefaultProc   = "/proc"
	DefaultCgroup = "/sys/fs/cgroup"
)

// systemSlice is the cgroup of system services.
const systemSlice = "system.slice"

// withDefaults returns o with empty roots defaulted.
func (o Options) withDefaults() Options {
	if o.Proc == "" {
		o.Proc = DefaultProc
	}
	if o.Cgroup == "" {
		o.Cgroup = DefaultCgroup
	}
	return o
}

// ValidUnitName reports whether name is a plain, non-template service unit
// name: no path separator, no "..", no "@" (an instance of a template unit
// lives under system-<template>.slice, never directly under system.slice,
// so it could never match), ending in ".service".
func ValidUnitName(name string) bool {
	if !strings.HasSuffix(name, ".service") || len(name) > 255 || len(name) <= len(".service") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return false
		}
	}
	return !strings.Contains(name, "..")
}

// UnitCgroupPath is the cgroup v2 path of a system service unit.
func UnitCgroupPath(unit string) string { return "/" + systemSlice + "/" + unit }

// InodeFunc returns the inode number of a directory. present is false when
// the directory does not exist; any other failure is an error.
type InodeFunc func(path string) (ino uint64, present bool, err error)

// MatchUnit returns the unit of units that p runs in. A peer read by its
// pidfd cgroup id matches a unit whose cgroup directory under cgroupRoot has
// that inode (a missing directory is not that unit; an unreadable one is an
// error). A peer read through /proc matches a unit whose cgroup path equals
// the peer's exactly, and only when PIDVerified. Anything else is an error:
// ErrUnverified, ErrNoUnit or the inode error.
func MatchUnit(p *Peer, cgroupRoot string, units []string, ino InodeFunc) (string, error) {
	if p == nil {
		return "", ErrUnverified
	}
	for _, u := range units {
		if !ValidUnitName(u) {
			return "", fmt.Errorf("match unit: %q is not a service unit name", u)
		}
	}
	switch p.Method {
	case MethodPidfdInfo:
		if p.CgroupID == 0 || !p.PIDVerified {
			return "", ErrUnverified
		}
		for _, u := range units {
			n, present, err := ino(filepath.Join(cgroupRoot, systemSlice, u))
			if err != nil {
				return "", fmt.Errorf("match unit %s: %w", u, err)
			}
			if present && n == p.CgroupID {
				return u, nil
			}
		}
		return "", ErrNoUnit
	case MethodPidfdProc, MethodPidProc:
		if !p.PIDVerified || p.CgroupPath == "" {
			return "", ErrUnverified
		}
		for _, u := range units {
			if p.CgroupPath == UnitCgroupPath(u) {
				return u, nil
			}
		}
		return "", ErrNoUnit
	}
	return "", ErrUnverified
}

// ParseCgroupV2 returns the cgroup v2 path of a /proc/<pid>/cgroup file: the
// path of its one "0::" line. No such line, or more than one, is an error.
func ParseCgroupV2(b []byte) (string, error) {
	path := ""
	found := 0
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "0::"); ok {
			path = v
			found++
		}
	}
	switch {
	case found == 0:
		return "", errors.New("parse cgroup: no cgroup v2 line")
	case found > 1:
		return "", errors.New("parse cgroup: more than one cgroup v2 line")
	case !strings.HasPrefix(path, "/"):
		return "", fmt.Errorf("parse cgroup: %q is not an absolute path", path)
	}
	return path, nil
}

// ParseStatusIDs returns the thread group id (Tgid) and the four uids of
// the Uid line (real, effective, saved set, file system) of a
// /proc/<pid>/status file. A missing or malformed line is an error.
func ParseStatusIDs(b []byte) (tgid int64, uids [4]uint32, err error) {
	var haveTgid, haveUID bool
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		switch k {
		case "Tgid":
			if len(f) != 1 {
				return 0, uids, errors.New("parse status: malformed Tgid")
			}
			n, perr := strconv.ParseInt(f[0], 10, 64)
			if perr != nil || n <= 0 {
				return 0, uids, errors.New("parse status: malformed Tgid")
			}
			tgid, haveTgid = n, true
		case "Uid":
			if len(f) != len(uids) {
				return 0, uids, errors.New("parse status: malformed Uid")
			}
			for i := range uids {
				n, perr := strconv.ParseUint(f[i], 10, 32)
				if perr != nil {
					return 0, uids, errors.New("parse status: malformed Uid")
				}
				uids[i] = uint32(n)
			}
			haveUID = true
		}
	}
	if !haveTgid || !haveUID {
		return 0, uids, errors.New("parse status: no Tgid or Uid line")
	}
	return tgid, uids, nil
}

// ParseStartTime returns the start time (field 22) of a /proc/<pid>/stat
// file. The command name (field 2) may hold spaces and parentheses, so the
// fields are counted from the last ')'.
func ParseStartTime(b []byte) (uint64, error) {
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, errors.New("parse stat: no command name")
	}
	// Fields after the command name start at field 3 (state).
	f := strings.Fields(s[i+1:])
	const startTimeIndex = 22 - 3
	if len(f) <= startTimeIndex {
		return 0, errors.New("parse stat: too few fields")
	}
	v, err := strconv.ParseUint(f[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse stat: start time: %w", err)
	}
	if v == 0 {
		return 0, errors.New("parse stat: zero start time")
	}
	return v, nil
}
