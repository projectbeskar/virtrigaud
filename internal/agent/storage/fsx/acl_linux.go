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
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// ApplyACL sets the complete access ACL want on the inode with fsetxattr on
// the fd and then verifies the exact entry set by reading it back. It is
// model-A step 3: the base mode must already have been set with Chmod (or by
// CreateFile/Mkdir) on this handle, and Chmod is refused afterwards. want
// must be a complete model-A shape (see ModelAFileACL and ModelADirACL)
// including an explicit mask. A default ACL on a directory is refused.
func (f *File) ApplyACL(want ACL) error {
	if err := want.validate(); err != nil {
		return err
	}
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	if !f.baseModeSet.Load() {
		return fmt.Errorf("%w: %q", ErrACLBeforeChmod, f.rel)
	}
	if err := fsetxattr(f.r, fd, f.rel, XattrACLAccess, EncodeACL(want)); err != nil {
		return err
	}
	f.aclSet.Store(true)
	return verifyACL(f.r, fd, f.rel, want)
}

// VerifyACL reads system.posix_acl_access on the fd and requires exactly the
// entry set want, and no default ACL. It never looks at the group bits of
// st_mode, which with an ACL are the mask.
func (f *File) VerifyACL(want ACL) error {
	if err := want.validate(); err != nil {
		return err
	}
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	return verifyACL(f.r, fd, f.rel, want)
}

func verifyACL(r *Root, fd int, rel string, want ACL) error {
	raw, err := fgetxattr(r, fd, XattrACLAccess)
	if errors.Is(err, ErrNoAttr) {
		return fmt.Errorf("%w: %q has no extended ACL, want %s", ErrACLMismatch, rel, want)
	}
	if err != nil {
		return fmt.Errorf("read ACL of %q: %w", rel, err)
	}
	got, err := DecodeACL(raw)
	if err != nil {
		return fmt.Errorf("decode ACL of %q: %w", rel, err)
	}
	if !got.Equal(want) {
		return fmt.Errorf("%w: %q has %s, want %s", ErrACLMismatch, rel, got, want)
	}
	return refuseDefaultACL(r, fd, rel)
}

// RefuseDefaultACL returns ErrDefaultACL when the inode carries a default
// ACL (registration and verification refuse such a directory). An inode
// without one, or a filesystem that has no ACL support, passes.
func (f *File) RefuseDefaultACL() error {
	fd, done, err := f.use()
	if err != nil {
		return err
	}
	defer done()
	return refuseDefaultACL(f.r, fd, f.rel)
}

func refuseDefaultACL(r *Root, fd int, rel string) error {
	_, err := fgetxattr(r, fd, XattrACLDefault)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %q", ErrDefaultACL, rel)
	case errors.Is(err, ErrNoAttr), errors.Is(err, ErrUnsupported), errors.Is(err, unix.EINVAL):
		return nil
	}
	return fmt.Errorf("read default ACL of %q: %w", rel, err)
}

// ReadACL returns the decoded access ACL of the inode, or ErrNoAttr when it
// has none (the permissions are then the plain mode bits).
func (f *File) ReadACL() (ACL, error) {
	raw, err := f.GetXattr(XattrACLAccess)
	if err != nil {
		return nil, err
	}
	return DecodeACL(raw)
}
