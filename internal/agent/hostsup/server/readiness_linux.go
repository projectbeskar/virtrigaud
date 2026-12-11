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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// The readiness sample is the second half of the readiness assertion (the
// first is the launcher's report). After the launcher's report pipe reached
// its end, the helper reads, from outside, what /proc shows of the child it
// has not reaped: for every thread its ids, its groups, all five capability
// sets, no-new-privileges, the seccomp mode and filter count; the process's
// cgroup; and its resource limits. Those properties cannot be undone by an
// unprivileged process under no-new-privileges, so one passing sample holds
// for the workload's life. Filter content and Landlock are not visible from
// /proc: they rest on the report and the launcher's digest.

// errNotSampled: the process was gone before the sample completed.
var errNotSampled = errors.New("readiness: the process ended before it was sampled")

// errReadiness is wrapped by every mismatch of a sample.
var errReadiness = errors.New("readiness mismatch")

// readinessExpect is what a sample must show.
type readinessExpect struct {
	// pid is the child's pid (unreaped).
	pid int
	// uid and gid are the workload's (a slot's or a VM's).
	uid, gid uint32
	// groups are its supplementary groups (none, or the kvm group).
	groups []uint32
	// minFilters is the least Seccomp_filters count of every thread: the
	// helper's own (inherited) plus the launcher's.
	minFilters int
	// cgroup is the leaf's cgroup path.
	cgroup string
	// rlimits are the profile's limits, soft = hard.
	rlimits map[profile.Resource]uint64
}

// readinessSample is a passing sample.
type readinessSample struct {
	// startTime is the process's start time (stat field 22).
	startTime uint64
}

// limitNames are the /proc/<pid>/limits rows of the rlimit resources.
var limitNames = map[profile.Resource]string{
	profile.RlimitCPU: "Max cpu time", profile.RlimitFSIZE: "Max file size", profile.RlimitCORE: "Max core file size",
	profile.RlimitNPROC: "Max processes", profile.RlimitNOFILE: "Max open files", profile.RlimitMEMLOCK: "Max locked memory",
	profile.RlimitAS: "Max address space",
}

// The five capability sets of a status file.
var capFields = []string{"CapInh:", "CapPrm:", "CapEff:", "CapBnd:", "CapAmb:"}

// sampleReadiness samples the child under proc (the proc file system).
func sampleReadiness(proc string, e readinessExpect) (readinessSample, error) {
	dir := filepath.Join(proc, strconv.Itoa(e.pid))
	read := func(rel string) ([]byte, error) {
		b, err := readBounded(filepath.Join(dir, rel))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			return nil, errNotSampled
		}
		if err != nil {
			return nil, fmt.Errorf("readiness: read %s: %w", rel, err)
		}
		return b, nil
	}
	var out readinessSample
	stat, err := read("stat")
	if err != nil {
		return out, err
	}
	var p procInfo
	if err := parseStat(stat, &p); err != nil {
		return out, fmt.Errorf("readiness: %w", err)
	}
	out.startTime = p.start
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return out, errNotSampled
	}
	if err != nil {
		return out, fmt.Errorf("readiness: list threads: %w", err)
	}
	if len(tasks) == 0 {
		return out, errNotSampled
	}
	for _, t := range tasks {
		if _, err := strconv.Atoi(t.Name()); err != nil {
			continue
		}
		b, err := read(filepath.Join("task", t.Name(), "status"))
		if errors.Is(err, errNotSampled) {
			continue // a thread that ended
		}
		if err != nil {
			return out, err
		}
		if err := checkStatus(b, e); err != nil {
			return out, fmt.Errorf("thread %s: %w", t.Name(), err)
		}
	}
	cg, err := read("cgroup")
	if err != nil {
		return out, err
	}
	if got := strings.TrimSpace(string(cg)); got != "0::"+e.cgroup {
		return out, fmt.Errorf("%w: cgroup %q, want %q", errReadiness, got, "0::"+e.cgroup)
	}
	lim, err := read("limits")
	if err != nil {
		return out, err
	}
	if err := checkLimits(lim, e.rlimits); err != nil {
		return out, err
	}
	return out, nil
}

// statusField returns the value of a status line (key with its colon).
func statusField(b []byte, key string) (string, bool) {
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, key); ok {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}

// checkStatus checks one thread's status.
func checkStatus(b []byte, e readinessExpect) error {
	for key, want := range map[string]uint32{"Uid:": e.uid, "Gid:": e.gid} {
		v, ok := statusField(b, key)
		f := strings.Fields(v)
		if !ok || len(f) != 4 {
			return fmt.Errorf("%w: %s missing", errReadiness, key)
		}
		for _, s := range f {
			if s != strconv.FormatUint(uint64(want), 10) {
				return fmt.Errorf("%w: %s %q, want %d", errReadiness, key, v, want)
			}
		}
	}
	want := make([]string, 0, len(e.groups))
	for _, g := range e.groups {
		want = append(want, strconv.FormatUint(uint64(g), 10))
	}
	v, ok := statusField(b, "Groups:")
	got := strings.Join(strings.Fields(v), " ")
	if guard.Off(guard.VMMVMReadinessGroups) && got != "" {
		got = strings.Join(want, " ")
	}
	if !ok || got != strings.Join(want, " ") {
		return fmt.Errorf("%w: supplementary groups %q, want %q", errReadiness, v, strings.Join(want, " "))
	}
	for _, key := range capFields {
		v, ok := statusField(b, key)
		if !ok || v != "0000000000000000" {
			return fmt.Errorf("%w: %s %q", errReadiness, key, v)
		}
	}
	if v, ok := statusField(b, "NoNewPrivs:"); !ok || v != "1" {
		return fmt.Errorf("%w: NoNewPrivs %q", errReadiness, v)
	}
	if v, ok := statusField(b, "Seccomp:"); !ok || v != "2" {
		return fmt.Errorf("%w: Seccomp %q", errReadiness, v)
	}
	v, ok = statusField(b, "Seccomp_filters:")
	n, err := strconv.Atoi(v)
	if !ok || err != nil || n < e.minFilters {
		return fmt.Errorf("%w: Seccomp_filters %q, want at least %d", errReadiness, v, e.minFilters)
	}
	return nil
}

// unlimited is RLIM_INFINITY.
const unlimited = ^uint64(0)

// checkLimits checks /proc/<pid>/limits against the profile's limits.
func checkLimits(b []byte, want map[profile.Resource]uint64) error {
	lines := strings.Split(string(b), "\n")
	for res, v := range want {
		name, ok := limitNames[res]
		if !ok {
			return fmt.Errorf("%w: rlimit %d has no limits row", errReadiness, res)
		}
		found := false
		for _, line := range lines {
			rest, ok := strings.CutPrefix(line, name+" ")
			if !ok {
				continue
			}
			f := strings.Fields(rest)
			if len(f) < 2 {
				return fmt.Errorf("%w: limits row %q", errReadiness, line)
			}
			soft, err1 := parseLimit(f[0])
			hard, err2 := parseLimit(f[1])
			if err1 != nil || err2 != nil || soft != v || hard != v {
				return fmt.Errorf("%w: %s %s/%s, want %d", errReadiness, name, f[0], f[1], v)
			}
			found = true
			break
		}
		if !found {
			return fmt.Errorf("%w: no %q limits row", errReadiness, name)
		}
	}
	return nil
}

// parseLimit parses a limits value.
func parseLimit(s string) (uint64, error) {
	if s == "unlimited" {
		return unlimited, nil
	}
	return strconv.ParseUint(s, 10, 64)
}
