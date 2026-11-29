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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Filesystem types.
const (
	fsXFS  = "xfs"
	fsExt4 = "ext4"
)

// refusedFSTypes are refused by name, so that the refusal says why.
var refusedFSTypes = map[string]bool{
	"btrfs": true, "zfs": true, "tmpfs": true, "overlay": true, "ceph": true, "cifs": true, "smb3": true,
	"nfs": true, "nfs4": true, "fuse": true, "ramfs": true, "squashfs": true,
}

// checkFSType returns the UNSUPPORTED_FS detail for an fs type that cannot
// hold a pool, or "".
func checkFSType(t string) string {
	if t == fsXFS || t == fsExt4 || guard.Off(guard.PoolFSType) {
		return ""
	}
	if refusedFSTypes[t] || strings.HasPrefix(t, "fuse.") || strings.HasPrefix(t, "nfs") {
		return t
	}
	return "fs_type_" + t
}

// SysPaths are the read-only host paths the identity probe reads. Each one
// can point at a fixture tree in tests.
type SysPaths struct {
	// Sys is sysfs (default /sys).
	Sys string
	// UdevData is udev's database (default /run/udev/data).
	UdevData string
	// ByUUID holds the filesystem UUID links (default /dev/disk/by-uuid).
	// Only the links are read, never the device nodes they point to.
	ByUUID string
	// MountInfo is the mount table (default /proc/self/mountinfo).
	MountInfo string
	// Proc is procfs, for an admin peer's login uid and session
	// (default /proc).
	Proc string
}

func (s SysPaths) withDefaults() SysPaths {
	if s.Sys == "" {
		s.Sys = "/sys"
	}
	if s.UdevData == "" {
		s.UdevData = "/run/udev/data"
	}
	if s.ByUUID == "" {
		s.ByUUID = "/dev/disk/by-uuid"
	}
	if s.MountInfo == "" {
		s.MountInfo = "/proc/self/mountinfo"
	}
	if s.Proc == "" {
		s.Proc = "/proc"
	}
	return s
}

// readMounts reads and parses the mount table.
func (s SysPaths) readMounts() ([]Mount, error) {
	f, err := os.Open(s.MountInfo)
	if err != nil {
		return nil, fmt.Errorf("open mount table: %w", err)
	}
	defer func() { _ = f.Close() }()
	return ParseMountInfo(f)
}

// Identity is what the probe found about the filesystem a pool lives on.
type Identity struct {
	// FSType is the filesystem type.
	FSType string
	// FSUUID is the filesystem UUID.
	FSUUID string
	// Device is the identity of the top-level device.
	Device Device
	// Chain is the device chain, top first (informational, never compared).
	Chain []Device
	// Encrypted is set when every path from the top device down to each
	// leaf disk passes through a LUKS1 or LUKS2 dm-crypt mapping. This
	// guards against a misconfigured stack (an unencrypted volume, a volume
	// spanning an encrypted and a plain device, plain dm-crypt), not against
	// a hostile root, who can build any device stack.
	Encrypted bool
}

// errNoIdentity is wrapped by probe failures that refuse the pool.
var errNoIdentity = errors.New("no stable identity")

// identityProbe reads the identity of the filesystem on device maj:min. ioctl
// is the FS_IOC_GETFSUUID route, tried first; nil skips it.
type identityProbe struct {
	paths         SysPaths
	ioctl         func() (string, error)
	allowUnstable bool
}

// probe returns the identity of a mount, or a RefusedError detail.
func (p identityProbe) probe(m Mount) (Identity, string, error) {
	id := Identity{FSType: m.FSType}
	u, err := p.fsUUID(m.Major, m.Minor)
	if err != nil {
		return Identity{}, "", err
	}
	if u == "" && !guard.Off(guard.PoolFSUUIDRequired) {
		return Identity{}, detailNoFSUUID, nil
	}
	id.FSUUID = u
	devDir, err := filepath.EvalSymlinks(filepath.Join(p.paths.Sys, "dev", "block", m.DevKey()))
	if err != nil {
		return Identity{}, "", fmt.Errorf("resolve the sysfs node of %s: %w", m.DevKey(), err)
	}
	dev, ok, err := p.deviceID(devDir, m)
	if err != nil {
		return Identity{}, "", err
	}
	if !ok {
		if !p.allowUnstable && !guard.Off(guard.PoolStableDevice) {
			return Identity{}, detailUnstableDevice, nil
		}
		dev = Device{Kind: "unstable", ID: filepath.Base(devDir)}
	}
	id.Device = dev
	id.Chain, id.Encrypted = p.chain(devDir)
	return id, "", nil
}

// fsUUID finds the filesystem UUID: FS_IOC_GETFSUUID where the kernel has
// it, else udev's database for the device, else the one by-uuid link whose
// target's name resolves through sysfs to the device. f_fsid is never used.
func (p identityProbe) fsUUID(maj, min uint32) (string, error) {
	if p.ioctl != nil {
		if u, err := p.ioctl(); err == nil && u != "" {
			return u, nil
		}
	}
	if u := p.udevProp(maj, min, "ID_FS_UUID"); u != "" {
		return u, nil
	}
	return p.byUUID(maj, min)
}

// udevProp reads one property of the block device maj:min from udev's
// database, or "".
func (p identityProbe) udevProp(maj, min uint32, key string) string {
	f, err := os.Open(filepath.Join(p.paths.UdevData, fmt.Sprintf("b%d:%d", maj, min)))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	prefix := "E:" + key + "="
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), prefix); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// byUUID resolves each /dev/disk/by-uuid link's target name through
// /sys/class/block/<name>/dev and returns the link name that matches maj:min.
// No device node is opened or stat-ed. More than one match is refused.
func (p identityProbe) byUUID(maj, min uint32) (string, error) {
	ents, err := os.ReadDir(p.paths.ByUUID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read the by-uuid links: %w", err)
	}
	want := fmt.Sprintf("%d:%d", maj, min)
	var matches []string
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join(p.paths.ByUUID, e.Name()))
		if err != nil {
			continue
		}
		name := filepath.Base(target)
		b, err := os.ReadFile(filepath.Join(p.paths.Sys, "class", "block", name, "dev"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(b)) == want {
			matches = append(matches, e.Name())
		}
	}
	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1 && !guard.Off(guard.PoolUdevSingleMatch):
		sort.Strings(matches)
		return "", fmt.Errorf("%w: %d filesystem UUID links resolve to device %s", errNoIdentity, len(matches), want)
	case len(matches) > 1:
		return matches[0], nil
	}
	return "", nil
}

// readAttr reads a sysfs attribute, trimmed; "" when absent.
func readAttr(dir string, rel ...string) string {
	b, err := os.ReadFile(filepath.Join(append([]string{dir}, rel...)...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// deviceID returns the stable identity of the top-level device at devDir:
// its dm UUID, its md UUID, or, for a partition, the parent disk's identity
// plus the partition's UUID (or number); for a whole disk, its WWN, NVMe
// identifier or serial. ok is false when the device has none (a loop device,
// a dm device without a UUID).
func (p identityProbe) deviceID(devDir string, m Mount) (Device, bool, error) {
	if exists(filepath.Join(devDir, "dm")) {
		u := readAttr(devDir, "dm", "uuid")
		return Device{Kind: "dm-uuid", ID: u}, u != "", nil
	}
	if exists(filepath.Join(devDir, "md")) {
		u := readAttr(devDir, "md", "uuid")
		return Device{Kind: "md-uuid", ID: u}, u != "", nil
	}
	if exists(filepath.Join(devDir, "partition")) {
		parent, ok := diskID(filepath.Dir(devDir))
		if !ok {
			return Device{}, false, nil
		}
		part := p.udevProp(m.Major, m.Minor, "ID_PART_ENTRY_UUID")
		if part == "" {
			part = "p" + readAttr(devDir, "partition")
		}
		return Device{Kind: parent.Kind + "-part", ID: parent.ID + "/" + part}, true, nil
	}
	d, ok := diskID(devDir)
	return d, ok, nil
}

// diskID returns a whole disk's stable identifier.
func diskID(dir string) (Device, bool) {
	if exists(filepath.Join(dir, "loop")) {
		return Device{}, false
	}
	for _, c := range []struct{ kind, rel string }{
		{"nvme-eui", "wwid"}, {"nvme-eui", "eui"}, {"nvme-eui", "nguid"},
		{"wwn", "device/wwid"}, {"virtio-serial", "serial"}, {"serial", "device/serial"},
	} {
		if v := readAttr(dir, filepath.FromSlash(c.rel)); v != "" {
			return Device{Kind: c.kind, ID: v}, true
		}
	}
	return Device{}, false
}

// maxChain bounds the device chain walk.
const maxChain = 64

// chain walks the device chain from devDir down through slaves/, and the
// parent disk of a partition. It reports whether every path down to a leaf
// passes through a LUKS mapping.
func (p identityProbe) chain(devDir string) ([]Device, bool) {
	var out []Device
	anyLUKS := false
	seen := map[string]bool{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxChain || len(out) >= maxChain || seen[dir] {
			return
		}
		seen[dir] = true
		name := filepath.Base(dir)
		switch {
		case exists(filepath.Join(dir, "dm")):
			u := readAttr(dir, "dm", "uuid")
			anyLUKS = anyLUKS || isEncryption(u)
			out = append(out, Device{Kind: "dm", ID: name + ":" + u})
		case exists(filepath.Join(dir, "md")):
			out = append(out, Device{Kind: "md", ID: name + ":" + readAttr(dir, "md", "uuid")})
		case exists(filepath.Join(dir, "partition")):
			out = append(out, Device{Kind: "part", ID: name})
		default:
			out = append(out, Device{Kind: "disk", ID: name})
		}
		for _, next := range lowerDevices(dir) {
			walk(next, depth+1)
		}
	}
	walk(devDir, 0)
	if guard.Off(guard.PoolEncryptedEveryPath) {
		return out, anyLUKS
	}
	return out, covered(devDir, 0, map[string]bool{})
}

// isEncryption reports whether a dm UUID names a LUKS1 or LUKS2 mapping.
// Plain dm-crypt (CRYPT-PLAIN-) has no header, no key slots and no
// integrity of its parameters, and does not count.
func isEncryption(dmUUID string) bool {
	if guard.Off(guard.PoolEncryptedLUKSOnly) {
		return strings.HasPrefix(dmUUID, "CRYPT-")
	}
	return strings.HasPrefix(dmUUID, "CRYPT-LUKS1-") || strings.HasPrefix(dmUUID, "CRYPT-LUKS2-")
}

// lowerDevices returns the devices dir is built on: its slaves, or the
// parent disk of a partition.
func lowerDevices(dir string) []string {
	if exists(filepath.Join(dir, "partition")) {
		return []string{filepath.Dir(dir)}
	}
	ents, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if next, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", e.Name())); err == nil {
			out = append(out, next)
		}
	}
	return out
}

// covered reports whether every path from dir down to a leaf passes through
// a LUKS mapping: dir is one, or it is built on lower devices that all are
// covered. A leaf that is not one, a cycle or a chain deeper than maxChain is
// not covered.
func covered(dir string, depth int, onPath map[string]bool) bool {
	if depth > maxChain || onPath[dir] {
		return false
	}
	if exists(filepath.Join(dir, "dm")) && isEncryption(readAttr(dir, "dm", "uuid")) {
		return true
	}
	lower := lowerDevices(dir)
	if len(lower) == 0 {
		return false
	}
	onPath[dir] = true
	defer delete(onPath, dir)
	for _, l := range lower {
		if !covered(l, depth+1, onPath) {
			return false
		}
	}
	return true
}
