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

// Package fsverb holds the rules of the filesystem helper role's verbs
// (setting and clearing a binding's project quota, relabelling a VM file)
// that the helper and the agent share: the target kinds, the path grammar
// of each verb, the project id and limit ranges, the conversion of a byte
// limit to quota blocks and the label map of the helper configuration.
//
// It is pure: it reads and writes nothing.
package fsverb

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// The kinds of a target, as in Target.kind.
const (
	// KindDir is a directory.
	KindDir uint32 = 1
	// KindFile is a regular file.
	KindFile uint32 = 2
)

// BasicBlock is the unit of a project quota's block limits (Q_XSETQLIM).
const BasicBlock = 512

// MarkerName is the pool marker at the pool root.
const MarkerName = ".vrtg-pool"

// MaxMarker bounds the pool marker.
const MaxMarker = 4096

// Errors. Each refusal wraps one of them.
var (
	// ErrGrammar: a path, kind or label type the verb does not accept.
	ErrGrammar = errors.New("outside the verb's grammar")
	// ErrRange: a project id or limit outside the configured range.
	ErrRange = errors.New("outside the configured range")
	// ErrUnconfigured: the configuration lacks what the verb needs.
	ErrUnconfigured = errors.New("not configured")
)

// Names on a pool, as the binding layer writes them.
const (
	vmPart    = `[0-9a-z-]{1,128}`
	hexPart   = `[0-9a-f]{32}`
	stagePart = `staging/` + vmPart + `\.` + hexPart + `\.` + hexPart
	filePart  = `(disk\.raw|seed\.iso|data-[a-z0-9][a-z0-9-]{0,62}\.raw)(\.part)?`
)

var (
	stagingRE      = regexp.MustCompile(`^` + stagePart + `$`)
	bindingRE      = regexp.MustCompile(`^vms/` + vmPart + `/` + hexPart + `$`)
	trashOpRE      = regexp.MustCompile(`^trash/` + hexPart + `$`)
	trashBindingRE = regexp.MustCompile(`^trash/` + hexPart + `/` + hexPart + `$`)
	stagingFileRE  = regexp.MustCompile(`^` + stagePart + `/` + filePart + `$`)
	hex32RE        = regexp.MustCompile(`^` + hexPart + `$`)
)

// grammar returns err unless ok (or the grammar guard is off).
func grammar(ok bool, format string, args ...any) error {
	if ok || guard.Off(guard.HelperFSPathGrammar) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrGrammar, fmt.Sprintf(format, args...))
}

// CheckSetQuota accepts a binding directory being staged (before any file
// is created in it) or a published binding directory (a grow raises its
// limit).
func CheckSetQuota(rel string, kind uint32) error {
	return grammar(kind == KindDir && (stagingRE.MatchString(rel) || bindingRE.MatchString(rel)),
		"set a project quota on %q (kind %d)", rel, kind)
}

// IsPublishedBinding reports whether rel is a published binding directory
// (vms/<vm>/<binding>).
func IsPublishedBinding(rel string) bool { return bindingRE.MatchString(rel) }

// CheckClearQuota accepts a binding directory in the trash (or the trash
// directory of its operation) or one being staged.
func CheckClearQuota(rel string, kind uint32) error {
	return grammar(kind == KindDir && (trashOpRE.MatchString(rel) || trashBindingRE.MatchString(rel) || stagingRE.MatchString(rel)),
		"clear a project quota on %q (kind %d)", rel, kind)
}

// CheckRelabel accepts a binding directory being staged (label type VM
// directory) or a disk or seed file in it (label type VM image). Labels are
// set in staging only, before the binding is published, so a published
// binding is never relabelled.
func CheckRelabel(rel string, kind uint32, t label.Type) error {
	var ok bool
	switch kind {
	case KindDir:
		ok = stagingRE.MatchString(rel)
	case KindFile:
		ok = stagingFileRE.MatchString(rel)
	}
	if err := grammar(ok, "relabel %q (kind %d)", rel, kind); err != nil {
		return err
	}
	fits := (kind == KindDir && t == label.TypeVMDir) || (kind == KindFile && t == label.TypeVMImage)
	if !fits && !guard.Off(guard.HelperFSLabelTypeKind) {
		return fmt.Errorf("%w: label type %s on kind %d", ErrGrammar, t, kind)
	}
	return nil
}

// CheckProjectID accepts a project id inside the configured range (never
// 0).
func CheckProjectID(p config.ProjectIDs, id uint32) error {
	if p.Count == 0 {
		return fmt.Errorf("project ids: %w", ErrUnconfigured)
	}
	if guard.Off(guard.HelperFSProjectRange) {
		return nil
	}
	if id == 0 || id < p.Base || uint64(id) >= uint64(p.Base)+uint64(p.Count) {
		return fmt.Errorf("%w: project id %d outside [%d, %d)", ErrRange, id, p.Base, uint64(p.Base)+uint64(p.Count))
	}
	return nil
}

// QuotaBlocks converts a hard limit in bytes to 512-byte quota blocks,
// rounding up. A zero limit is refused (the kernel reads 0 as unlimited),
// as is one above the configured per-binding maximum and one whose block
// count no longer converts back to bytes (the kernel would wrap it to a
// small or unlimited value).
func QuotaBlocks(p config.ProjectIDs, hardBytes uint64) (uint64, error) {
	if p.MaxBytesPerBinding == 0 {
		return 0, fmt.Errorf("per-binding maximum: %w", ErrUnconfigured)
	}
	if hardBytes == 0 && !guard.Off(guard.HelperFSQuotaNonzero) {
		return 0, fmt.Errorf("%w: a zero hard limit is unlimited", ErrRange)
	}
	if hardBytes > p.MaxBytesPerBinding && !guard.Off(guard.HelperFSQuotaMax) {
		return 0, fmt.Errorf("%w: hard limit %d above the per-binding maximum %d", ErrRange, hardBytes, p.MaxBytesPerBinding)
	}
	blocks := hardBytes / BasicBlock
	if hardBytes%BasicBlock != 0 {
		blocks++
	}
	if blocks > math.MaxUint64/BasicBlock && !guard.Off(guard.HelperFSQuotaOverflow) {
		return 0, fmt.Errorf("%w: hard limit %d overflows in quota blocks", ErrRange, hardBytes)
	}
	return blocks, nil
}

// LabelMap is the label map of the helper configuration.
func LabelMap(s config.SELinux) label.Map {
	return label.Map{
		User: s.User, Role: s.Role, Sensitivity: s.Sensitivity, VMImage: s.Types.VMImage, VMDir: s.Types.VMDir,
		CatMin: clampCategory(s.Categories.Min), CatMax: clampCategory(s.Categories.Max),
	}
}

// clampCategory narrows a configured category (at most label.MaxCategory
// in a valid configuration) to uint16; anything larger becomes a value
// label.Map.Configured refuses.
func clampCategory(c uint32) uint16 {
	if c > label.MaxCategory {
		return label.MaxCategory + 1
	}
	return uint16(c) // #nosec G115 -- c <= label.MaxCategory
}

// ParseUUID parses a lower-case UUID, dashed (8-4-4-4-12) or as 32 hex
// digits.
func ParseUUID(s string) ([16]byte, error) {
	var out [16]byte
	h := s
	if len(s) == 36 {
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return out, fmt.Errorf("%w: UUID %q", ErrGrammar, s)
		}
		h = strings.ReplaceAll(s, "-", "")
	}
	if !hex32RE.MatchString(h) {
		return out, fmt.Errorf("%w: UUID %q", ErrGrammar, s)
	}
	if _, err := hex.Decode(out[:], []byte(h)); err != nil {
		return out, fmt.Errorf("%w: UUID %q", ErrGrammar, s)
	}
	return out, nil
}

// PoolIdentity returns the configured filesystem UUID and marker UUID of
// pool p; a pool without both is unconfigured: the helper never acts on a
// pool whose identity it cannot check.
func PoolIdentity(p config.Pool) (fs, marker [16]byte, err error) {
	if p.FSUUID == "" || p.PoolUUID == "" {
		return fs, marker, fmt.Errorf("pool %s identity: %w", p.Name, ErrUnconfigured)
	}
	if fs, err = ParseUUID(p.FSUUID); err != nil {
		return fs, marker, err
	}
	if marker, err = ParseUUID(p.PoolUUID); err != nil {
		return fs, marker, err
	}
	if fs == ([16]byte{}) || marker == ([16]byte{}) {
		return fs, marker, fmt.Errorf("pool %s identity: an all-zero UUID: %w", p.Name, ErrUnconfigured)
	}
	return fs, marker, nil
}

// FindPool returns the configured pool named name.
func FindPool(c *config.Config, name string) (config.Pool, error) {
	for _, p := range c.Pools {
		if p.Name == name {
			return p, nil
		}
	}
	return config.Pool{}, fmt.Errorf("%w: unknown pool %q", ErrGrammar, name)
}
