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

// Package label is the mandatory-access-control (SELinux) label of VM
// files, shared by the per-host agent and its filesystem helper.
//
// A label is never carried as a free string. It is a Key: a label type (VM
// disk image or VM directory) and the VM's category pair. Each side renders
// the Key with the same Map (the label parts from the helper
// configuration) through one canonical renderer, and a label read back from
// an inode is compared by meaning (user, role, type, sensitivity and the set
// of categories), never byte for byte: the kernel reports a context in its
// own canonical spelling, which may write a pair of adjacent categories
// either as a range or as a list.
//
// The package is pure: it reads and writes nothing.
package label

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// Type is a label type of VM files.
type Type uint8

// The label types.
const (
	// TypeUnspecified is no type; never valid.
	TypeUnspecified Type = 0
	// TypeVMImage labels a VM's disk images and seed.
	TypeVMImage Type = 1
	// TypeVMDir labels a VM's binding directory.
	TypeVMDir Type = 2
)

// String is the type's name for logs.
func (t Type) String() string {
	switch t {
	case TypeVMImage:
		return "vm_image"
	case TypeVMDir:
		return "vm_dir"
	}
	return "unspecified"
}

// Bounds.
const (
	// MaxCategory is the largest category number.
	MaxCategory = 1023
	// MaxContext bounds a context string that Parse accepts.
	MaxContext = 4096
)

// Key is the structured label of a VM file: its type and the VM's two
// categories, C1 < C2.
type Key struct {
	// Type is the label type.
	Type Type
	// C1 and C2 are the VM's categories, C1 < C2.
	C1, C2 uint16
}

// Map holds the parts of a label that come from the configuration: the
// SELinux user, role and sensitivity, the type name of each label type and
// the range of categories a VM may be given.
type Map struct {
	// User, Role and Sensitivity are the fixed parts of every label.
	User, Role, Sensitivity string
	// VMImage and VMDir are the type names of TypeVMImage and TypeVMDir.
	VMImage, VMDir string
	// CatMin and CatMax bound the categories (inclusive).
	CatMin, CatMax uint16
}

// Errors.
var (
	// ErrUnconfigured: the Map lacks a part a label needs.
	ErrUnconfigured = errors.New("label: the label map is not configured")
	// ErrInvalid: a Key or a context is malformed.
	ErrInvalid = errors.New("label: invalid label")
	// ErrOutOfRange: a category is outside the configured range.
	ErrOutOfRange = errors.New("label: category out of range")
	// ErrMismatch: a context is not the Key's label.
	ErrMismatch = errors.New("label: the context is not the expected label")
)

var (
	partRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	sensRE = regexp.MustCompile(`^s[0-9]{1,4}$`)
	catRE  = regexp.MustCompile(`^c([0-9]{1,4})$`)
)

// Configured reports whether m holds every part a label needs.
func (m Map) Configured() bool {
	for _, p := range []string{m.User, m.Role, m.VMImage, m.VMDir} {
		if !partRE.MatchString(p) {
			return false
		}
	}
	return sensRE.MatchString(m.Sensitivity) && m.CatMin <= m.CatMax && m.CatMax <= MaxCategory
}

// TypeName returns the configured type name of t.
func (m Map) TypeName(t Type) (string, error) {
	switch t {
	case TypeVMImage:
		return m.VMImage, nil
	case TypeVMDir:
		return m.VMDir, nil
	}
	return "", fmt.Errorf("%w: type %d", ErrInvalid, t)
}

// Check validates k against m: m is configured, the type is known, C1 < C2
// and both are within the configured range.
func (k Key) Check(m Map) error {
	if !m.Configured() {
		return ErrUnconfigured
	}
	if _, err := m.TypeName(k.Type); err != nil {
		return err
	}
	if k.C1 >= k.C2 && !guard.Off(guard.LabelCategoryRange) {
		return fmt.Errorf("%w: categories c%d and c%d are not in increasing order", ErrInvalid, k.C1, k.C2)
	}
	if (k.C1 < m.CatMin || k.C2 > m.CatMax) && !guard.Off(guard.LabelCategoryRange) {
		return fmt.Errorf("%w: c%d,c%d outside c%d..c%d", ErrOutOfRange, k.C1, k.C2, m.CatMin, m.CatMax)
	}
	return nil
}

// Render returns the canonical context of k: user:role:type:sensitivity
// followed by the categories, written "c<C1>.c<C2>" when they are adjacent
// and "c<C1>,c<C2>" otherwise. The kernel accepts either spelling and may
// report the other; compare with Match, never with ==.
func (k Key) Render(m Map) (string, error) {
	if err := k.Check(m); err != nil {
		return "", err
	}
	typ, _ := m.TypeName(k.Type)
	sep := ","
	if k.C2 == k.C1+1 {
		sep = "."
	}
	return fmt.Sprintf("%s:%s:%s:%s:c%d%sc%d", m.User, m.Role, typ, m.Sensitivity, k.C1, sep, k.C2), nil
}

// Context is a parsed security context with a single sensitivity level.
type Context struct {
	// User, Role, Type and Sensitivity are the context's parts.
	User, Role, Type, Sensitivity string
	// Categories is the category set, sorted, without duplicates.
	Categories []uint16
}

// Parse parses a context "user:role:type:sensitivity[:categories]", where
// categories is a comma-separated list of "cN" and "cN.cM" (an inclusive
// range, N < M). A trailing NUL is accepted. Sensitivity ranges ("s0-s1"),
// overlapping or unordered category items and categories above MaxCategory
// are refused.
func Parse(s string) (Context, error) {
	s = strings.TrimSuffix(s, "\x00")
	if len(s) == 0 || len(s) > MaxContext {
		return Context{}, fmt.Errorf("%w: context length %d", ErrInvalid, len(s))
	}
	parts := strings.SplitN(s, ":", 5)
	if len(parts) < 4 {
		return Context{}, fmt.Errorf("%w: %q has no sensitivity", ErrInvalid, s)
	}
	for _, p := range parts[:3] {
		if !partRE.MatchString(p) {
			return Context{}, fmt.Errorf("%w: %q has a malformed part", ErrInvalid, s)
		}
	}
	if !sensRE.MatchString(parts[3]) {
		return Context{}, fmt.Errorf("%w: %q has a malformed or ranged sensitivity", ErrInvalid, s)
	}
	c := Context{User: parts[0], Role: parts[1], Type: parts[2], Sensitivity: parts[3]}
	if len(parts) == 4 {
		return c, nil
	}
	cats, err := parseCategories(parts[4])
	if err != nil {
		return Context{}, err
	}
	c.Categories = cats
	return c, nil
}

// parseCategories parses a category list in increasing order.
func parseCategories(s string) ([]uint16, error) {
	var out []uint16
	next := 0 // the smallest category the next item may start at
	for _, item := range strings.Split(s, ",") {
		lo, hi, err := parseItem(item)
		if err != nil {
			return nil, err
		}
		if lo < next {
			return nil, fmt.Errorf("%w: categories %q are not in increasing order", ErrInvalid, s)
		}
		for c := lo; c <= hi; c++ {
			out = append(out, uint16(c)) // #nosec G115 -- c <= MaxCategory
		}
		next = hi + 1
	}
	return out, nil
}

// parseItem parses "cN" or "cN.cM" (N < M).
func parseItem(item string) (lo, hi int, err error) {
	a, b, isRange := strings.Cut(item, ".")
	if lo, err = parseCat(a); err != nil {
		return 0, 0, err
	}
	if !isRange {
		return lo, lo, nil
	}
	if hi, err = parseCat(b); err != nil {
		return 0, 0, err
	}
	if hi <= lo {
		return 0, 0, fmt.Errorf("%w: category range %q", ErrInvalid, item)
	}
	return lo, hi, nil
}

// parseCat parses "cN" with N <= MaxCategory.
func parseCat(s string) (int, error) {
	m := catRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%w: category %q", ErrInvalid, s)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n > MaxCategory {
		return 0, fmt.Errorf("%w: category %q", ErrInvalid, s)
	}
	return n, nil
}

// Match returns nil when got, a context read back from an inode, is the
// label of k under m: the same user, role, type and sensitivity and exactly
// the categories {C1, C2}, whichever spelling the kernel used.
func (k Key) Match(m Map, got string) error {
	want, err := k.Render(m)
	if err != nil {
		return err
	}
	if guard.Off(guard.LabelStructuredCompare) {
		if strings.TrimSuffix(got, "\x00") != want {
			return fmt.Errorf("%w: %q, want %q", ErrMismatch, got, want)
		}
		return nil
	}
	c, err := Parse(got)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	typ, _ := m.TypeName(k.Type)
	if c.User != m.User || c.Role != m.Role || c.Type != typ || c.Sensitivity != m.Sensitivity ||
		!slices.Equal(c.Categories, []uint16{k.C1, k.C2}) {
		return fmt.Errorf("%w: %q, want %q", ErrMismatch, got, want)
	}
	return nil
}
