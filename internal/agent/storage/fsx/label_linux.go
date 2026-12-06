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

package fsx

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// Location names an inode by its pool and its path below the pool root
// (for example "staging/<vm>.<binding>.<op>/disk.raw.part"). A Labeler that
// asks a privileged helper to relabel the inode passes it on: the helper
// opens the path itself under its own pool descriptor and checks that it is
// the same inode; it never acts on a descriptor of the agent's.
type Location struct {
	// Pool is the pool's name.
	Pool string
	// Rel is the path below the pool root.
	Rel string
}

// Labeler is the hook through which an inode receives, and is checked
// against, its mandatory-access-control label (SELinux type and per-VM
// categories). The label is a structured label.Key, never a string: the
// side that sets it and the side that checks it render it from the same
// label map. The label is set on the inode before the binding is published
// and is part of the identity check at boot.
type Labeler interface {
	// Apply sets the label k on the inode of f, which is at at.
	Apply(ctx context.Context, f *File, at Location, k label.Key) error
	// Verify returns nil when the inode of f carries the label k.
	Verify(f *File, k label.Key) error
}

// NopLabeler is the Labeler of hosts without SELinux: it sets and checks
// nothing.
type NopLabeler struct{}

// Apply does nothing.
func (NopLabeler) Apply(context.Context, *File, Location, label.Key) error { return nil }

// Verify does nothing.
func (NopLabeler) Verify(*File, label.Key) error { return nil }

// XattrLabeler is a Labeler that writes and reads security.selinux directly
// on the fd. It works for a process holding the SELinux relabel rights, or
// as root in tests; the agent itself asks the filesystem helper instead.
type XattrLabeler struct {
	// Map renders the label.
	Map label.Map
}

// Apply sets security.selinux on the fd.
func (x XattrLabeler) Apply(_ context.Context, f *File, _ Location, k label.Key) error {
	want, err := k.Render(x.Map)
	if err != nil {
		return fmt.Errorf("set label on %q: %w", f.rel, err)
	}
	if err := f.SetXattr(XattrSELinux, []byte(want)); err != nil {
		if errors.Is(err, ErrUnsupported) {
			return fmt.Errorf("%w: %w", ErrNoLabel, err)
		}
		return fmt.Errorf("set label on %q: %w", f.rel, err)
	}
	return nil
}

// Verify compares security.selinux on the fd with the label k.
func (x XattrLabeler) Verify(f *File, k label.Key) error { return VerifyLabel(f, x.Map, k) }

// VerifyLabel returns nil when the inode of f carries the label k rendered
// with m. The comparison is by meaning (label.Key.Match), so the kernel's
// spelling of the categories does not matter.
func VerifyLabel(f *File, m label.Map, k label.Key) error {
	got, err := f.Label()
	if err != nil {
		return err
	}
	if err := k.Match(m, got); err != nil {
		return fmt.Errorf("label of %q: %w", f.rel, err)
	}
	return nil
}

// Label returns the security.selinux label of the inode without a trailing
// NUL. ErrNoLabel is returned when the host or filesystem has no labels or
// the inode has none.
func (f *File) Label() (string, error) {
	raw, err := f.GetXattr(XattrSELinux)
	if err != nil {
		if errors.Is(err, ErrNoAttr) || errors.Is(err, ErrUnsupported) {
			return "", fmt.Errorf("%w: %w", ErrNoLabel, err)
		}
		return "", err
	}
	return string(bytes.TrimRight(raw, "\x00")), nil
}
