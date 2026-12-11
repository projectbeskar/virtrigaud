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

package fsx

import (
	"errors"
	"fmt"
)

// Sentinel errors returned (wrapped) by this package. Match them with
// errors.Is.
var (
	// ErrUnsupported means the platform or the kernel lacks something the
	// package requires.
	ErrUnsupported = errors.New("fsx: unsupported")
	// ErrNoOpenat2 means paths cannot be resolved at all: openat2 is
	// unavailable (ENOSYS, typically a seccomp filter) and the equivalent
	// component walk cannot run either, because statx does not report mount
	// ids (or is filtered too). It wraps ErrUnsupported.
	ErrNoOpenat2 = fmt.Errorf("%w: openat2 is not available", ErrUnsupported)
	// ErrEscape means a relative path was refused: absolute, containing a
	// dot-dot component, or (from the kernel) a symlink, magic link, mount
	// crossing or escape from the root.
	ErrEscape = errors.New("fsx: path refused")
	// ErrFaulted means the sticky fsync-fault latch is set: nothing is
	// fsynced through this package again until the owner replaces the latch.
	ErrFaulted = errors.New("fsx: storage fault latched")
	// ErrNoBtime means statx did not return the birth time.
	ErrNoBtime = errors.New("fsx: birth time not reported")
	// ErrACLMismatch means the access ACL on an inode is not exactly the
	// expected entry set.
	ErrACLMismatch = errors.New("fsx: unexpected access ACL")
	// ErrDefaultACL means an inode carries a default ACL, which is forbidden
	// on every pool directory.
	ErrDefaultACL = errors.New("fsx: default ACL present")
	// ErrACLMalformed means the ACL xattr cannot be decoded or is not a
	// complete model-A entry set.
	ErrACLMalformed = errors.New("fsx: malformed ACL")
	// ErrChmodAfterACL means a chmod was attempted on an inode that has an
	// extended ACL, where chmod would rewrite the mask.
	ErrChmodAfterACL = errors.New("fsx: chmod after ACL refused")
	// ErrACLBeforeChmod means an ACL was set on a handle whose base mode was
	// not set first.
	ErrACLBeforeChmod = errors.New("fsx: ACL set before the base mode")
	// ErrLockBusy means a byte-range lock conflicts with one held elsewhere.
	ErrLockBusy = errors.New("fsx: lock held by another open file description")
	// ErrLockReplaced means the lock file at the path is no longer the inode
	// that was opened.
	ErrLockReplaced = errors.New("fsx: lock file replaced")
	// ErrNotRegular means a file that must be regular is not.
	ErrNotRegular = errors.New("fsx: not a regular file")
	// ErrCloneUnsupported means FICLONE is not supported for the pair of
	// files (EOPNOTSUPP, EXDEV or EINVAL).
	ErrCloneUnsupported = errors.New("fsx: reflink not supported")
	// ErrNoLabel means the filesystem or host does not support
	// security.selinux labels.
	ErrNoLabel = errors.New("fsx: security labels not supported")
	// ErrNotPreallocated means a marker write exceeds, or was not preceded
	// by, the pre-allocation.
	ErrNotPreallocated = errors.New("fsx: marker space not pre-allocated")
	// ErrClosed means the handle is closed.
	ErrClosed = errors.New("fsx: closed")
	// ErrNoAttr means an extended attribute is not set.
	ErrNoAttr = errors.New("fsx: attribute not set")
	// ErrReservedXattr means SetXattr was given an ACL attribute name; ACLs
	// are set only through ApplyACL, which keeps the mode and ACL order.
	ErrReservedXattr = errors.New("fsx: attribute reserved for ApplyACL")
	// ErrName means a directory entry name is not a single plain component.
	ErrName = errors.New("fsx: invalid entry name")
)

// Fault describes the first durability fault latched by a Latch.
type Fault struct {
	// Op names the operation that failed, for example "fsync" or "fsync-dir".
	Op string
	// Ref is a caller-supplied reference for the object (a name, never
	// content).
	Ref string
	// Err is the underlying error.
	Err error
}

// Error implements error.
func (f *Fault) Error() string {
	return fmt.Sprintf("fsx: %s %s: %v", f.Op, f.Ref, f.Err)
}

// Unwrap returns the underlying error.
func (f *Fault) Unwrap() error { return f.Err }
