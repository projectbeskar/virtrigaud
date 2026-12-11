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

// Package config is the configuration of the per-host agent's host helpers
// (development builds only): helper.json, which the helpers and the agent
// both read.
//
// The file is read only after hostcheck.CheckRootOwnedFile: it and every
// directory above it are owned by root, writable by root only, and not
// symbolic links. Unknown keys and trailing data are refused. The user id
// ranges (agent, signer, VM scope anchor, workload slots, VMs) must not
// overlap, so that no identity a helper hands out can ever be mistaken for
// another. Fields that a later helper verb uses (pools, project ids, the
// security label map) are validated and stored now.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/peercred"
)

// Paths and bounds.
const (
	// EtcPath is the host's configuration, preferred when present.
	EtcPath = "/etc/virtrigaud/helper.json"
	// ImagePath is the configuration shipped in the host image.
	ImagePath = "/usr/share/virtrigaud/helper.json"
	// MaxBytes bounds the file.
	MaxBytes = 64 << 10
	// MaxBytesPerBinding caps projectIDs.maxBytesPerBinding (1 EiB), well
	// below the largest limit a kernel quota format accepts.
	MaxBytesPerBinding = 1 << 60
	// ProtocolVersion is the only protocol version this build speaks.
	ProtocolVersion = 1
	// maxLabel bounds a security label.
	maxLabel = 255
	// maxUnits bounds a unit list.
	maxUnits = 8
	// maxPools bounds the pool list.
	maxPools = 64
	// digestDomain separates the configuration digest from other hashes.
	digestDomain = "virtrigaud host helper configuration v1\n"
)

// DefaultPaths are the places the configuration is looked for, in order.
var DefaultPaths = []string{EtcPath, ImagePath}

// ErrInvalid is wrapped by every refusal of a configuration's content.
var ErrInvalid = errors.New("invalid host helper configuration")

// Config is helper.json.
type Config struct {
	// ProtocolVersion must be ProtocolVersion.
	ProtocolVersion uint32 `json:"protocolVersion"`
	// Agent is the agent the helpers serve.
	Agent Agent `json:"agent"`
	// HelperLabels are the security labels the agent expects of each helper
	// role ("" for none).
	HelperLabels HelperLabels `json:"helperLabels"`
	// SignerUID is the host key signer's uid.
	SignerUID uint32 `json:"signerUID"`
	// AnchorUID is the uid of the VM scope's anchor process.
	AnchorUID uint32 `json:"anchorUID"`
	// SlotUIDs are the uids of workload slots.
	SlotUIDs Range `json:"slotUIDs"`
	// VMUIDs are the uids of VMs.
	VMUIDs Range `json:"vmUIDs"`
	// Pools are the storage pools the filesystem role may act in.
	Pools []Pool `json:"pools"`
	// ProjectIDs are the filesystem project ids the filesystem role may
	// assign.
	ProjectIDs ProjectIDs `json:"projectIDs"`
	// SELinux is the security label map of VM files.
	SELinux SELinux `json:"selinux"`
	// Leaves are the limits of leaf cgroups.
	Leaves Leaves `json:"leaves"`
	// Slots is the number of concurrent workload slots.
	Slots uint32 `json:"slots"`
	// VMScope configures the VM scope. Optional when the file is read; the
	// scope role refuses to create a scope while StateMount is unset.
	VMScope VMScope `json:"vmScope"`
	// VMLeaves enables VM leaves and bounds them (absent: no VM leaf is
	// ever created and every VM spawn is refused).
	VMLeaves *VMLeaves `json:"vmLeaves,omitempty"`
	// KVMGID is the group that owns /dev/kvm: the one supplementary group a
	// VMM runs with. Required with VMLeaves; it may not fall in the slot or
	// VM uid ranges, whose ids are also the workloads' primary groups.
	KVMGID uint32 `json:"kvmGID,omitempty"`
}

// VMLeaves bounds the VM leaves.
type VMLeaves struct {
	// MaxVMLeaves caps the VM leaves (and the VM scope's room for them).
	MaxVMLeaves uint32 `json:"maxVMLeaves"`
	// MemoryMaxBytes is the largest memory.max of a VM leaf.
	MemoryMaxBytes uint64 `json:"memoryMaxBytes"`
	// PidsMax is the largest pids.max of a VM leaf.
	PidsMax uint32 `json:"pidsMax"`
	// HostMemoryBytes is the memory budget of every VM together: the
	// memory.max of vms/. MemoryMaxBytes × MaxVMLeaves may not exceed it.
	HostMemoryBytes uint64 `json:"hostMemoryBytes"`
}

// MaxVMLeavesLimit bounds vmLeaves.maxVMLeaves.
const MaxVMLeavesLimit = 4096

// VMEnabled reports whether VM leaves and VM spawns are configured.
func (c *Config) VMEnabled() bool { return c.VMLeaves != nil && c.VMUIDs.Count > 0 && c.KVMGID != 0 }

// VMLeafCapacity is the room for VM leaves under the VM scope: the
// descendant bound of vms/ and its share of the scope's (0 without VM
// leaves).
func (c *Config) VMLeafCapacity() int {
	if !c.VMEnabled() {
		return 0
	}
	return int(c.VMLeaves.MaxVMLeaves)
}

// VMScope configures the VM scope.
type VMScope struct {
	// StateMount is the mount point of the file system that holds the
	// agent's state directory ("/" when it lives on the root file system).
	// The scope is created only while it is mounted.
	StateMount string `json:"stateMount"`
	// StateFSUUID is the filesystem UUID that mount must carry ("" for no
	// check).
	StateFSUUID string `json:"stateFSUUID"`
}

// Agent identifies the agent.
type Agent struct {
	// UID is the agent's uid; never 0.
	UID uint32 `json:"uid"`
	// Units are the systemd units the agent's processes may run in, per
	// class of verb.
	Units AgentUnits `json:"units"`
	// SELinuxLabel is the agent's security label ("" for none).
	SELinuxLabel string `json:"selinuxLabel"`
}

// AgentUnits are the expected peer units per class of verb.
type AgentUnits struct {
	// Default are the units every verb accepts.
	Default []string `json:"default"`
	// ShutdownKill are the units the kill and scope status verbs accept in
	// addition (the VM shutdown unit). Must be empty until VMs run.
	ShutdownKill []string `json:"shutdownKill"`
}

// HelperLabels are the expected security labels of the helper roles.
type HelperLabels struct {
	// Scope is the scope role's label.
	Scope string `json:"scope"`
	// VMM is the vmm role's label.
	VMM string `json:"vmm"`
	// FS is the filesystem role's label.
	FS string `json:"fs"`
}

// Range is a range of ids: [Base, Base+Count). Count 0 is no range.
type Range struct {
	// Base is the first id.
	Base uint32 `json:"base"`
	// Count is the number of ids.
	Count uint32 `json:"count"`
}

// Pool is one storage pool.
type Pool struct {
	// Name is the pool's name.
	Name string `json:"name"`
	// Mount is the pool's mount point.
	Mount string `json:"mount"`
	// FSUUID is the filesystem UUID the pool must be on.
	FSUUID string `json:"fsUUID"`
	// PoolUUID is the pool marker's UUID (its pool_uuid, as 32 hex digits
	// or as a dashed UUID).
	PoolUUID string `json:"poolUUID"`
}

// ProjectIDs is the project id range and the per-binding limit.
type ProjectIDs struct {
	// Base is the first project id.
	Base uint32 `json:"base"`
	// Count is the number of project ids.
	Count uint32 `json:"count"`
	// MaxBytesPerBinding is the largest hard limit of one binding.
	MaxBytesPerBinding uint64 `json:"maxBytesPerBinding"`
}

// SELinux is the label map of VM files.
type SELinux struct {
	// User, Role and Sensitivity are the fixed parts of a label.
	User        string `json:"user"`
	Role        string `json:"role"`
	Sensitivity string `json:"sensitivity"`
	// Types are the label types.
	Types SELinuxTypes `json:"types"`
	// Categories is the category range.
	Categories CategoryRange `json:"categories"`
}

// SELinuxTypes are the label types of VM files.
type SELinuxTypes struct {
	// VMImage labels disk images.
	VMImage string `json:"vmImage"`
	// VMDir labels VM directories.
	VMDir string `json:"vmDir"`
}

// CategoryRange is an inclusive category range.
type CategoryRange struct {
	// Min and Max bound the categories.
	Min uint32 `json:"min"`
	Max uint32 `json:"max"`
}

// Leaves are the limits of leaf cgroups.
type Leaves struct {
	// MaxHelperLeaves caps the helper leaves.
	MaxHelperLeaves uint32 `json:"maxHelperLeaves"`
	// MemoryMaxBytes is a helper leaf's memory.max.
	MemoryMaxBytes uint64 `json:"memoryMaxBytes"`
	// PidsMax is a helper leaf's pids.max.
	PidsMax uint32 `json:"pidsMax"`
}

var (
	poolName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	uuidRe    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hex32Re   = regexp.MustCompile(`^[0-9a-f]{32}$`) // a pool marker's pool_uuid
	labelPart = regexp.MustCompile(`^[a-z0-9_]{0,64}$`)
	sensRe    = regexp.MustCompile(`^(s[0-9]{1,4})?$`)
)

// Find returns the first of paths that exists. A path that exists and
// cannot be checked is an error, not a reason to try the next.
func Find(p hostcheck.Probe, paths []string) (string, error) {
	for _, path := range paths {
		_, err := p.Lstat(path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("find host helper configuration %s: %w", path, err)
		}
	}
	return "", fmt.Errorf("no host helper configuration in %s: %w", strings.Join(paths, ", "), fs.ErrNotExist)
}

// Load checks that path is root-owned (hostcheck.CheckRootOwnedFile), reads
// it and parses it.
func Load(p hostcheck.Probe, path string) (*Config, error) {
	if err := hostcheck.CheckRootOwnedFile(p, path); err != nil {
		return nil, fmt.Errorf("load host helper configuration: %w", err)
	}
	b, err := p.ReadFile(path, MaxBytes)
	if err != nil {
		return nil, fmt.Errorf("load host helper configuration %s: %w", path, err)
	}
	c, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("load host helper configuration %s: %w", path, err)
	}
	return c, nil
}

// Parse decodes and validates a configuration.
func Parse(b []byte) (*Config, error) {
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrInvalid, MaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// invalid wraps ErrInvalid.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Validate checks every rule of the package documentation.
func (c *Config) Validate() error {
	if c.ProtocolVersion != ProtocolVersion {
		return invalid("protocolVersion %d, want %d", c.ProtocolVersion, ProtocolVersion)
	}
	if err := c.validateIdentities(); err != nil {
		return err
	}
	if err := c.validateUnits(); err != nil {
		return err
	}
	for name, l := range map[string]string{
		"agent.selinuxLabel": c.Agent.SELinuxLabel, "helperLabels.scope": c.HelperLabels.Scope,
		"helperLabels.vmm": c.HelperLabels.VMM, "helperLabels.fs": c.HelperLabels.FS,
	} {
		if !validLabel(l) {
			return invalid("%s is not a security label", name)
		}
	}
	if err := c.validatePools(); err != nil {
		return err
	}
	if c.ProjectIDs.Count > 0 && (c.ProjectIDs.Base == 0 || overflows(c.ProjectIDs.Base, c.ProjectIDs.Count)) {
		return invalid("projectIDs must start above 0 and end below 2^32")
	}
	if c.ProjectIDs.MaxBytesPerBinding > MaxBytesPerBinding {
		return invalid("projectIDs.maxBytesPerBinding must be at most 2^60")
	}
	s := c.SELinux
	if !labelPart.MatchString(s.User) || !labelPart.MatchString(s.Role) || !labelPart.MatchString(s.Types.VMImage) ||
		!labelPart.MatchString(s.Types.VMDir) || !sensRe.MatchString(s.Sensitivity) {
		return invalid("selinux holds a malformed label part")
	}
	if s.Categories.Min > s.Categories.Max || s.Categories.Max > 1023 {
		return invalid("selinux.categories must be an ordered range within 0..1023")
	}
	if c.Leaves.MaxHelperLeaves == 0 || c.Leaves.MemoryMaxBytes == 0 || c.Leaves.PidsMax == 0 {
		return invalid("leaves: maxHelperLeaves, memoryMaxBytes and pidsMax must be positive")
	}
	if err := c.validateVMLeaves(); err != nil {
		return err
	}
	return c.validateVMScope()
}

// validateVMLeaves checks the VM leaf section and the kvm group.
func (c *Config) validateVMLeaves() error {
	v := c.VMLeaves
	switch {
	case v == nil && c.KVMGID != 0:
		return invalid("kvmGID needs vmLeaves")
	case v == nil:
		return nil
	case v.MaxVMLeaves == 0 || v.MemoryMaxBytes == 0 || v.PidsMax == 0 || v.HostMemoryBytes == 0:
		return invalid("vmLeaves: maxVMLeaves, memoryMaxBytes, pidsMax and hostMemoryBytes must be positive")
	case v.MemoryMaxBytes > v.HostMemoryBytes/uint64(v.MaxVMLeaves):
		return invalid("vmLeaves: memoryMaxBytes × maxVMLeaves exceeds hostMemoryBytes")
	case v.MaxVMLeaves > MaxVMLeavesLimit:
		return invalid("vmLeaves.maxVMLeaves must be at most %d", MaxVMLeavesLimit)
	case c.VMUIDs.Count == 0 || v.MaxVMLeaves > c.VMUIDs.Count:
		return invalid("vmLeaves needs a vmUIDs range with at least maxVMLeaves ids")
	case c.KVMGID == 0:
		return invalid("vmLeaves needs kvmGID (the group of /dev/kvm, never 0)")
	case inRange(c.KVMGID, c.VMUIDs) || inRange(c.KVMGID, c.SlotUIDs):
		return invalid("kvmGID %d falls in a slot or VM id range", c.KVMGID)
	case c.KVMGID == c.Agent.UID || c.KVMGID == c.SignerUID || c.KVMGID == c.AnchorUID:
		// Their system users' groups have their uids' numbers.
		return invalid("kvmGID %d is the agent's, the signer's or the anchor's group", c.KVMGID)
	}
	return nil
}

// inRange reports whether id is in r.
func inRange(id uint32, r Range) bool {
	return r.Count > 0 && id >= r.Base && uint64(id) < uint64(r.Base)+uint64(r.Count)
}

// validateVMScope checks the VM scope section.
func (c *Config) validateVMScope() error {
	v := c.VMScope
	switch {
	case v.StateMount == "" && v.StateFSUUID != "":
		return invalid("vmScope.stateFSUUID needs vmScope.stateMount")
	case v.StateMount == "":
		return nil
	case !filepath.IsAbs(v.StateMount) || filepath.Clean(v.StateMount) != v.StateMount:
		return invalid("vmScope.stateMount must be a clean absolute path")
	case underRun(v.StateMount):
		return invalid("vmScope.stateMount %s is under /run", v.StateMount)
	case hiddenFromHelpers(v.StateMount):
		return invalid("vmScope.stateMount %s is under a directory the helpers' units hide or replace", v.StateMount)
	case v.StateFSUUID != "" && !uuidRe.MatchString(v.StateFSUUID):
		return invalid("vmScope.stateFSUUID is not a lower-case UUID")
	}
	return nil
}

// validateIdentities checks that no uid is root and that the identities and
// ranges are pairwise disjoint.
func (c *Config) validateIdentities() error {
	single := map[string]uint32{"agent.uid": c.Agent.UID, "signerUID": c.SignerUID, "anchorUID": c.AnchorUID}
	for name, id := range single {
		if id == 0 {
			return invalid("%s must not be 0 (root)", name)
		}
	}
	type span struct {
		name     string
		lo, hiEx uint64
	}
	var spans []span
	for name, id := range single {
		spans = append(spans, span{name, uint64(id), uint64(id) + 1})
	}
	for name, r := range map[string]Range{"slotUIDs": c.SlotUIDs, "vmUIDs": c.VMUIDs} {
		if r.Count == 0 {
			continue
		}
		if r.Base == 0 || overflows(r.Base, r.Count) {
			return invalid("%s must start above 0 and end below 2^32", name)
		}
		spans = append(spans, span{name, uint64(r.Base), uint64(r.Base) + uint64(r.Count)})
	}
	slices.SortFunc(spans, func(a, b span) int { return strings.Compare(a.name, b.name) })
	for i := range spans {
		for j := i + 1; j < len(spans); j++ {
			a, b := spans[i], spans[j]
			if a.lo < b.hiEx && b.lo < a.hiEx {
				return invalid("%s and %s overlap", a.name, b.name)
			}
		}
	}
	return nil
}

// overflows reports whether [base, base+count) passes 2^32.
func overflows(base, count uint32) bool { return uint64(base)+uint64(count) > 1<<32 }

// validateUnits checks the expected peer units.
func (c *Config) validateUnits() error {
	u := c.Agent.Units
	if len(u.Default) == 0 || len(u.Default) > maxUnits {
		return invalid("agent.units.default must list 1 to %d units", maxUnits)
	}
	// The shutdown path does not run VMs through the helpers yet: no unit
	// but the agent's own may ask anything.
	if len(u.ShutdownKill) != 0 {
		return invalid("agent.units.shutdownKill must be empty in this version")
	}
	seen := map[string]bool{}
	for _, n := range u.Default {
		if !peercred.ValidUnitName(n) {
			return invalid("agent.units.default: %q is not a service unit name", n)
		}
		if seen[n] {
			return invalid("agent.units.default: %q listed twice", n)
		}
		seen[n] = true
	}
	return nil
}

// validatePools checks the pool list.
func (c *Config) validatePools() error {
	if len(c.Pools) > maxPools {
		return invalid("more than %d pools", maxPools)
	}
	names, mounts := map[string]bool{}, map[string]bool{}
	for i, p := range c.Pools {
		switch {
		case !poolName.MatchString(p.Name):
			return invalid("pools[%d].name %q is not a pool name", i, p.Name)
		case names[p.Name]:
			return invalid("pools[%d].name %q listed twice", i, p.Name)
		case p.Mount == "" || !filepath.IsAbs(p.Mount) || filepath.Clean(p.Mount) != p.Mount || p.Mount == "/":
			return invalid("pools[%d].mount must be a clean absolute path other than /", i)
		case underRun(p.Mount):
			return invalid("pools[%d].mount %s is under /run, which the helpers cannot reach", i, p.Mount)
		case hiddenFromHelpers(p.Mount):
			return invalid("pools[%d].mount %s is under a directory the helpers' units hide or replace", i, p.Mount)
		case mounts[p.Mount]:
			return invalid("pools[%d].mount %s listed twice", i, p.Mount)
		case p.FSUUID != "" && !uuidRe.MatchString(p.FSUUID):
			return invalid("pools[%d].fsUUID is not a lower-case UUID", i)
		case p.PoolUUID != "" && !uuidRe.MatchString(p.PoolUUID) && !hex32Re.MatchString(p.PoolUUID):
			return invalid("pools[%d].poolUUID is not a lower-case UUID or 32 hex digits", i)
		case zeroUUID(p.FSUUID) || zeroUUID(p.PoolUUID):
			return invalid("pools[%d]: an all-zero UUID identifies nothing", i)
		}
		names[p.Name], mounts[p.Mount] = true, true
	}
	return nil
}

// hiddenDirs are the directories the helper units hide or replace with
// private ones (ProtectHome=, PrivateTmp=, the kernel file systems,
// PrivateDevices=): a pool under one would be invisible to the filesystem
// role, and every request would fail with a misleading reason.
var hiddenDirs = []string{"/home", "/root", "/tmp", "/var/tmp", "/proc", "/sys", "/dev"}

// hiddenFromHelpers reports whether path is one of hiddenDirs or below one.
func hiddenFromHelpers(path string) bool {
	for _, r := range hiddenDirs {
		if path == r || strings.HasPrefix(path, r+"/") {
			return true
		}
	}
	return false
}

// zeroUUID reports whether u is a UUID of only zero digits.
func zeroUUID(u string) bool {
	return u != "" && strings.Trim(u, "0-") == ""
}

// underRun reports whether path is /run, /var/run or below either.
func underRun(path string) bool {
	for _, r := range []string{"/run", "/var/run"} {
		if path == r || strings.HasPrefix(path, r+"/") {
			return true
		}
	}
	return false
}

// validLabel accepts "" or printable ASCII without spaces, at most maxLabel
// bytes.
func validLabel(l string) bool {
	if len(l) > maxLabel {
		return false
	}
	for i := 0; i < len(l); i++ {
		if l[i] <= ' ' || l[i] > '~' {
			return false
		}
	}
	return true
}

// LabelFor returns the configured label of a helper role by name ("scope",
// "vmm", "fs"); "" for an unknown role.
func (h HelperLabels) LabelFor(role string) string {
	switch role {
	case "scope":
		return h.Scope
	case "vmm":
		return h.VMM
	case "fs":
		return h.FS
	}
	return ""
}

// Digest is the SHA-256 of a canonical encoding of the whole configuration
// (pools in name order). The helper reports it at IDENTIFY and the agent
// compares it with its own, so that a helper still running on an older
// configuration is noticed. Every field counts: each one is something the
// agent relies on a helper to enforce.
func (c *Config) Digest() []byte {
	cp := *c
	cp.Pools = slices.Clone(c.Pools)
	slices.SortFunc(cp.Pools, func(a, b Pool) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.Marshal(&cp)
	if err != nil {
		// A struct of strings and integers always encodes; an error would
		// be a bug, and a digest of nothing never matches a real one.
		return nil
	}
	h := sha256.New()
	h.Write([]byte(digestDomain))
	h.Write(b)
	return h.Sum(nil)
}
