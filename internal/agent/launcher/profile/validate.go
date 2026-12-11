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

package profile

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Refusals the generator reports.
var (
	// ErrCapability: a profile grants a capability.
	ErrCapability = errors.New("a profile may not grant a capability")
	// ErrEmptyAllowList: a profile allows no syscall.
	ErrEmptyAllowList = errors.New("empty seccomp allow-list")
	// ErrDuplicateSyscall: a syscall is listed twice.
	ErrDuplicateSyscall = errors.New("syscall listed twice")
	// ErrLandlockRequired: a profile does not require Landlock without
	// being a development or test-only profile that opts out with a reason.
	ErrLandlockRequired = errors.New("a profile must require Landlock (only development and test-only profiles may opt out, with a reason)")
	// ErrMemfdCreate: memfd_create is allowed without a justification.
	ErrMemfdCreate = errors.New("memfd_create may not be allowed without a justification")
	// ErrExecveAllowed: execve is allowed (exec goes through execveat of
	// the verified fd only).
	ErrExecveAllowed = errors.New("execve may not be allowed")
)

var (
	nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
)

// Validate refuses a profile the launcher must never be compiled with.
func Validate(p *Profile) error {
	if err := validate(p); err != nil {
		return fmt.Errorf("profile %s: %w", p.Key(), err)
	}
	return nil
}

func validate(p *Profile) error {
	if !nameRE.MatchString(p.Name) || p.Version == 0 || p.ID == 0 {
		return errors.New("name, version and id are required (name: a-z, 0-9, -)")
	}
	if len(p.Caps) != 0 {
		return fmt.Errorf("%w: %v", ErrCapability, p.Caps)
	}
	if len(p.Allow) == 0 {
		return ErrEmptyAllowList
	}
	if !p.Landlock.Required && (p.Landlock.OptOut == "" || !p.Dev && !p.TestOnly) {
		return ErrLandlockRequired
	}
	if err := validateCounts(p); err != nil {
		return err
	}
	if err := validateAllow(p.Allow); err != nil {
		return err
	}
	if err := validateWorkload(p); err != nil {
		return err
	}
	if p.UIDSource != UIDHelperSlot && p.UIDSource != UIDVM {
		return errors.New("unknown uid source")
	}
	if len(p.Groups) != 0 {
		return errors.New("literal supplementary groups are refused: a group id differs per host (use Group)")
	}
	switch p.Group {
	case GroupNone:
	case GroupKVM:
		if p.UIDSource != UIDVM {
			return errors.New("only a VM's workload runs with the kvm group")
		}
	default:
		return errors.New("unknown group source")
	}
	if len(p.FDs)+len(p.Assets) > MaxProfileFDs {
		return fmt.Errorf("at most %d profile fds and assets", MaxProfileFDs)
	}
	for i, fd := range p.FDs {
		switch fd.Kind {
		case FDRegular, FDPipe:
		case FDSocket:
			if fd.Access != AccessReadWrite || fd.Landlock != 0 {
				return fmt.Errorf("fd %d: a socket is read-write and takes no Landlock rule", FirstProfileFD+i)
			}
		case FDDirectory:
			if fd.Access != AccessRead || fd.Landlock&^dirRights != 0 {
				return fmt.Errorf("fd %d: a directory is read-only and its rule grants file reads and writes only", FirstProfileFD+i)
			}
			continue
		default:
			return fmt.Errorf("fd %d: unknown kind", FirstProfileFD+i)
		}
		if fd.Access > AccessReadWrite {
			return fmt.Errorf("fd %d: unknown access mode", FirstProfileFD+i)
		}
		if fd.Landlock != 0 && (fd.Kind != FDRegular || fd.Landlock&^FileRights != 0) {
			return fmt.Errorf("fd %d: Landlock rules on regular files only, with file rights only", FirstProfileFD+i)
		}
	}
	if err := validateAssets(p); err != nil {
		return err
	}
	for _, r := range p.Landlock.Paths {
		if !path.IsAbs(r.Path) || path.Clean(r.Path) != r.Path || r.Rights == 0 {
			return fmt.Errorf("Landlock path rule %q: an absolute clean path and rights are required", r.Path)
		}
	}
	slots, err := validateSlots(p.Slots)
	if err != nil {
		return err
	}
	if len(p.Argv) == 0 {
		return errors.New("empty argv template")
	}
	for _, a := range p.Argv {
		if a.Slot != "" {
			if _, ok := slots[a.Slot]; !ok {
				return fmt.Errorf("argv names unknown slot %q", a.Slot)
			}
		} else if a.Literal == "" {
			return errors.New("empty argv literal")
		}
		if a.Suffix != "" && (a.Slot == "" || !suffixRE.MatchString(a.Suffix)) {
			return fmt.Errorf("argv suffix %q: only after a slot, letters only", a.Suffix)
		}
	}
	for _, e := range p.Env {
		if !strings.Contains(e, "=") {
			return fmt.Errorf("env entry %q is not NAME=value", e)
		}
	}
	seenRes := map[Resource]bool{}
	for _, r := range p.Rlimits {
		if seenRes[r.Resource] {
			return fmt.Errorf("rlimit %d set twice", r.Resource)
		}
		seenRes[r.Resource] = true
		if r.Slot == "" {
			if r.Shift != 0 {
				return fmt.Errorf("rlimit %d: a shift without a slot", r.Resource)
			}
			continue
		}
		s, ok := slots[r.Slot]
		if !ok || s.Type != SlotDecimal {
			return fmt.Errorf("rlimit %d names %q, not a decimal slot", r.Resource, r.Slot)
		}
		// The largest slot value must not overflow: the launcher and the
		// helper compute the same limit and neither ever wraps.
		if _, ok := RlimitValue(r, s.Max); !ok {
			return fmt.Errorf("rlimit %d overflows at the slot's maximum", r.Resource)
		}
	}
	if p.StackedFilter != "" && p.UIDSource != UIDVM {
		return errors.New("only a VM's workload stacks its own seccomp filters")
	}
	return nil
}

// suffixRE is an argv suffix (a unit).
var suffixRE = regexp.MustCompile(`^[A-Za-z]{1,4}$`)

// dirRights are the Landlock rights a rule keyed on a directory descriptor
// may grant beneath it: reading and writing existing files, never creating,
// removing, truncating or executing one, nor listing the directory.
const dirRights = RightReadFile | RightWriteFile

// assetRights are the Landlock rights an asset rule may grant: read only.
const assetRights = RightReadFile

// validateAssets checks the launcher-verified files of a profile.
func validateAssets(p *Profile) error {
	if len(p.Assets) > MaxAssets {
		return fmt.Errorf("at most %d assets", MaxAssets)
	}
	seen := map[string]bool{}
	for _, a := range p.Assets {
		switch {
		case !nameRE.MatchString(a.Name) || seen[a.Name]:
			return fmt.Errorf("asset name %q", a.Name)
		case !path.IsAbs(a.Path) || path.Clean(a.Path) != a.Path:
			return fmt.Errorf("asset %s: path %q is not absolute and clean", a.Name, a.Path)
		case (len(a.Digests) == 0) == (a.BuildDigest == ""):
			return fmt.Errorf("asset %s: either pinned digests or a build-supplied digest", a.Name)
		case a.BuildDigest != "" && !p.Dev && !p.TestOnly:
			return fmt.Errorf("asset %s: only development profiles take a build-supplied digest", a.Name)
		case a.Landlock == 0 || a.Landlock&^assetRights != 0:
			return fmt.Errorf("asset %s: its Landlock rule grants read only", a.Name)
		case len(a.Digests) > MaxTableCount:
			return fmt.Errorf("asset %s: too many digests", a.Name)
		}
		if _, ok := LookupBuildArtefact(a.BuildDigest); a.BuildDigest != "" && !ok {
			return fmt.Errorf("asset %s: unknown build-supplied digest %q", a.Name, a.BuildDigest)
		}
		for _, d := range a.Digests {
			if b, err := hex.DecodeString(d); err != nil || len(b) != 32 {
				return fmt.Errorf("asset %s: digest %q is not a SHA-256", a.Name, d)
			}
		}
		seen[a.Name] = true
	}
	return nil
}

func validateAllow(rules []Rule) error {
	seen := map[string]bool{}
	for _, r := range rules {
		if _, ok := Syscalls[r.Syscall]; !ok {
			return fmt.Errorf("unknown syscall %q", r.Syscall)
		}
		if seen[r.Syscall] {
			return fmt.Errorf("%w: %s", ErrDuplicateSyscall, r.Syscall)
		}
		seen[r.Syscall] = true
		if r.Syscall == "execve" {
			return ErrExecveAllowed
		}
		if r.Syscall == "execveat" {
			return errors.New("execveat may not be listed: the policy allows only the launcher's own exec")
		}
		if r.Syscall == "memfd_create" && r.Justification == "" {
			return ErrMemfdCreate
		}
		for _, name := range FixedENOSYS {
			if r.Syscall == name {
				return fmt.Errorf("%s always fails with ENOSYS and may not be listed", name)
			}
		}
		for _, name := range Denied {
			if r.Syscall == name && name != "prctl" {
				return fmt.Errorf("%s is denied and may not be listed", name)
			}
		}
		switch r.Syscall {
		case "clone", "prctl", "open", "openat":
			if len(r.AnyOf) != 0 {
				return fmt.Errorf("%s takes no conditions: the policy imposes its own", r.Syscall)
			}
		case "write":
			if len(r.AnyOf) == 0 {
				return errors.New("write must name the fds it is allowed on")
			}
		}
		for _, m := range r.AnyOf {
			if len(m) == 0 {
				return fmt.Errorf("%s: empty alternative", r.Syscall)
			}
			for _, c := range m {
				if c.Arg > 5 {
					return fmt.Errorf("%s: argument index %d", r.Syscall, c.Arg)
				}
				mask := c.Mask
				if mask == 0 {
					mask = ^uint64(0)
				}
				low32Bad := c.Low32 && (c.Value>>32 != 0 || c.Mask>>32 != 0)
				if c.Value&^mask != 0 || low32Bad {
					return fmt.Errorf("%s: comparison value outside its mask", r.Syscall)
				}
			}
		}
	}
	return nil
}

// validateCounts refuses a profile whose tables would not fit the
// launcher's: more argv elements or slots than it holds, a count that
// would truncate in a uint8_t field, or an argv that could overflow its
// argv buffer.
func validateCounts(p *Profile) error {
	if len(p.Argv) > MaxArgv {
		return fmt.Errorf("argv template of %d elements (at most %d)", len(p.Argv), MaxArgv)
	}
	if len(p.Slots) > MaxSlots {
		return fmt.Errorf("%d slots (at most %d)", len(p.Slots), MaxSlots)
	}
	for what, n := range map[string]int{"env entries": len(p.Env) + 1, "digests": len(p.Workload.Digests),
		"rlimits": len(p.Rlimits), "Landlock path rules": len(p.Landlock.Paths)} {
		if n > MaxTableCount {
			return fmt.Errorf("%d %s (at most %d)", n, what, MaxTableCount)
		}
	}
	maxValue := map[string]int{}
	for _, s := range p.Slots {
		n := 20 // the longest uint64 decimal
		if s.Type == SlotEnum {
			n = 0
			for _, v := range s.Values {
				n = max(n, len(v))
			}
		}
		maxValue[s.Name] = n
	}
	total := 0
	for _, a := range p.Argv {
		total += len(a.Literal) + maxValue[a.Slot] + len(a.Suffix) + 1
	}
	if total > MaxArgvBytes {
		return fmt.Errorf("the workload argv can reach %d bytes (at most %d)", total, MaxArgvBytes)
	}
	return nil
}

func validateWorkload(p *Profile) error {
	w := p.Workload
	if !path.IsAbs(w.Path) || path.Clean(w.Path) != w.Path {
		return fmt.Errorf("workload path %q is not absolute and clean", w.Path)
	}
	if (len(w.Digests) == 0) == (w.BuildDigest == "") {
		return errors.New("a workload needs either pinned digests or a build-supplied digest")
	}
	if w.BuildDigest != "" && !p.Dev && !p.TestOnly {
		return errors.New("only development profiles take a build-supplied digest")
	}
	if _, ok := LookupBuildArtefact(w.BuildDigest); w.BuildDigest != "" && !ok {
		return fmt.Errorf("unknown build-supplied digest %q", w.BuildDigest)
	}
	for _, d := range w.Digests {
		b, err := hex.DecodeString(d)
		if err != nil || len(b) != 32 {
			return fmt.Errorf("digest %q is not a SHA-256", d)
		}
	}
	return nil
}

func validateSlots(slots []Slot) (map[string]Slot, error) {
	out := map[string]Slot{}
	for _, s := range slots {
		if !nameRE.MatchString(s.Name) || s.Name == "profile" || s.Name == "version" {
			return nil, fmt.Errorf("slot name %q", s.Name)
		}
		if _, dup := out[s.Name]; dup {
			return nil, fmt.Errorf("slot %q twice", s.Name)
		}
		switch s.Type {
		case SlotDecimal:
			if s.Min > s.Max || len(s.Values) != 0 {
				return nil, fmt.Errorf("slot %q: bad decimal range", s.Name)
			}
		case SlotEnum:
			if len(s.Values) == 0 || len(s.Values) > 16 {
				return nil, fmt.Errorf("slot %q: 1 to 16 enum values", s.Name)
			}
			for _, v := range s.Values {
				if !nameRE.MatchString(v) {
					return nil, fmt.Errorf("slot %q: enum value %q", s.Name, v)
				}
			}
		default:
			return nil, fmt.Errorf("slot %q: unknown type", s.Name)
		}
		out[s.Name] = s
	}
	return out, nil
}
