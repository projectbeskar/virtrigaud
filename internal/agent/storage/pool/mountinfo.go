//go:build virtrigaud_dev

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

package pool

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Mount is one line of /proc/self/mountinfo.
type Mount struct {
	// ID and Parent are the mount and parent mount identifiers.
	ID, Parent int
	// Major and Minor are the st_dev of the filesystem.
	Major, Minor uint32
	// Root is the path of the mounted directory inside its filesystem ("/"
	// for the filesystem's root).
	Root string
	// MountPoint is the mount point in the agent's mount namespace.
	MountPoint string
	// FSType is the filesystem type.
	FSType string
	// Source is the mount source.
	Source string
	// SuperOptions are the per-superblock options.
	SuperOptions []string
}

// DevKey returns "major:minor".
func (m Mount) DevKey() string { return fmt.Sprintf("%d:%d", m.Major, m.Minor) }

// HasSuperOption reports whether one of opts is a superblock option of m
// (an option with a value matches by its name).
func (m Mount) HasSuperOption(opts ...string) bool {
	for _, o := range m.SuperOptions {
		name, _, _ := strings.Cut(o, "=")
		for _, w := range opts {
			if name == w {
				return true
			}
		}
	}
	return false
}

// quotaEnforced reports whether the mount enforces project quotas: XFS
// prjquota (or its alias pquota), ext4 prjquota. Accounting without
// enforcement (XFS pqnoenforce) does not count: a quota that is not
// enforced does not stop a tenant from filling the pool.
func quotaEnforced(m Mount) bool {
	if m.HasSuperOption("pqnoenforce") && !guard.Off(guard.PoolQuotaEnforced) {
		return false
	}
	return m.HasSuperOption("prjquota", "pquota", "prjjquota")
}

// maxMountInfoLine bounds one mountinfo line.
const maxMountInfoLine = 64 << 10

// ParseMountInfo parses the mountinfo format (proc(5)). A malformed line is
// an error: a pool decision is never taken on a partial table.
func ParseMountInfo(r io.Reader) ([]Mount, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxMountInfoLine)
	var out []Mount
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		m, err := parseMountLine(line)
		if err != nil {
			return nil, fmt.Errorf("mountinfo line %d: %w", n, err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return out, nil
}

func parseMountLine(line string) (Mount, error) {
	f := strings.Fields(line)
	sep := -1
	for i := 6; i < len(f); i++ {
		if f[i] == "-" {
			sep = i
			break
		}
	}
	if len(f) < 10 || sep < 0 || len(f) < sep+4 {
		return Mount{}, fmt.Errorf("malformed: %d fields", len(f))
	}
	var m Mount
	var err error
	if m.ID, err = strconv.Atoi(f[0]); err != nil {
		return Mount{}, fmt.Errorf("mount id: %w", err)
	}
	if m.Parent, err = strconv.Atoi(f[1]); err != nil {
		return Mount{}, fmt.Errorf("parent id: %w", err)
	}
	maj, min, ok := strings.Cut(f[2], ":")
	if !ok {
		return Mount{}, fmt.Errorf("device %q", f[2])
	}
	ma, err := strconv.ParseUint(maj, 10, 32)
	if err != nil {
		return Mount{}, fmt.Errorf("device major: %w", err)
	}
	mi, err := strconv.ParseUint(min, 10, 32)
	if err != nil {
		return Mount{}, fmt.Errorf("device minor: %w", err)
	}
	m.Major, m.Minor = uint32(ma), uint32(mi)
	if m.Root, err = unescapeMount(f[3]); err != nil {
		return Mount{}, err
	}
	if m.MountPoint, err = unescapeMount(f[4]); err != nil {
		return Mount{}, err
	}
	m.FSType = f[sep+1]
	if m.Source, err = unescapeMount(f[sep+2]); err != nil {
		return Mount{}, err
	}
	m.SuperOptions = strings.Split(f[sep+3], ",")
	return m, nil
}

// unescapeMount undoes the kernel's octal escapes (\040 for a space, \011,
// \012 and \134).
func unescapeMount(s string) (string, error) {
	if !strings.Contains(s, `\`) {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+4 > len(s) {
			return "", fmt.Errorf("truncated escape in %q", s)
		}
		v, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
		if err != nil {
			return "", fmt.Errorf("bad escape in %q: %w", s, err)
		}
		b.WriteByte(byte(v))
		i += 3
	}
	return b.String(), nil
}

// FindMount returns the mount whose mount point is path. When several mounts
// stack on one path, the last one listed (the visible one) wins.
func FindMount(ms []Mount, path string) (Mount, bool) {
	var out Mount
	found := false
	for _, m := range ms {
		if m.MountPoint == path {
			out, found = m, true
		}
	}
	return out, found
}
