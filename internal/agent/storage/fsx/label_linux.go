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
	"errors"
	"fmt"
)

// Labeler is the hook through which an inode receives, and is checked
// against, its mandatory-access-control label (SELinux type and per-VM
// categories). Who performs the relabel, the agent or a privileged helper
// working on an fd the agent passes, is the caller's choice, so only the
// interface lives here. The label is set on the fd before the binding is
// published and is part of the identity check at boot.
type Labeler interface {
	// Apply sets the label want on the inode of f.
	Apply(f *File, want string) error
	// Verify returns nil when the inode of f carries exactly want.
	Verify(f *File, want string) error
}

// NopLabeler is the Labeler of hosts without SELinux: it sets and checks
// nothing.
type NopLabeler struct{}

// Apply does nothing.
func (NopLabeler) Apply(*File, string) error { return nil }

// Verify does nothing.
func (NopLabeler) Verify(*File, string) error { return nil }

// XattrLabeler is a Labeler that writes and reads security.selinux directly
// on the fd. It works for a process holding the SELinux relabel rights, or
// as root in tests.
type XattrLabeler struct{}

// Apply sets security.selinux on the fd.
func (XattrLabeler) Apply(f *File, want string) error {
	if err := f.SetXattr(XattrSELinux, []byte(want)); err != nil {
		if errors.Is(err, ErrUnsupported) {
			return fmt.Errorf("%w: %w", ErrNoLabel, err)
		}
		return fmt.Errorf("set label on %q: %w", f.rel, err)
	}
	return nil
}

// Verify compares security.selinux on the fd with want.
func (XattrLabeler) Verify(f *File, want string) error {
	got, err := f.Label()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("label of %q is %q, want %q", f.rel, got, want)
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
