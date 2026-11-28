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
	"encoding/binary"
	"fmt"
	"sort"
)

// Extended-attribute names used by the package.
const (
	// XattrACLAccess is the access ACL xattr.
	XattrACLAccess = "system.posix_acl_access"
	// XattrACLDefault is the default ACL xattr (directories only).
	XattrACLDefault = "system.posix_acl_default"
	// XattrSELinux is the SELinux label xattr.
	XattrSELinux = "security.selinux"
)

// ACLTag is the tag of a POSIX ACL entry.
type ACLTag uint16

// POSIX ACL entry tags (the on-disk values of the xattr format).
const (
	// TagUserObj is the owner entry.
	TagUserObj ACLTag = 0x01
	// TagUser is a named-user entry.
	TagUser ACLTag = 0x02
	// TagGroupObj is the owning-group entry.
	TagGroupObj ACLTag = 0x04
	// TagGroup is a named-group entry.
	TagGroup ACLTag = 0x08
	// TagMask is the mask entry.
	TagMask ACLTag = 0x10
	// TagOther is the other entry.
	TagOther ACLTag = 0x20
)

// Permission bits of an ACL entry.
const (
	// PermX is execute (search for directories).
	PermX uint16 = 1
	// PermW is write.
	PermW uint16 = 2
	// PermR is read.
	PermR uint16 = 4
)

const (
	aclVersion  = 2
	aclUndefID  = 0xFFFFFFFF
	aclHdrSize  = 4
	aclEntrySz  = 8
	aclMaxBytes = aclHdrSize + 32*aclEntrySz
)

// ACLEntry is one POSIX ACL entry. ID is meaningful for TagUser and
// TagGroup only and must be zero otherwise.
type ACLEntry struct {
	// Tag is the entry tag.
	Tag ACLTag
	// Perm is the rwx bit set (PermR|PermW|PermX).
	Perm uint16
	// ID is the uid or gid of a named entry.
	ID uint32
}

// String renders an entry in the getfacl short form without the uid name.
func (e ACLEntry) String() string {
	p := [3]byte{'-', '-', '-'}
	if e.Perm&PermR != 0 {
		p[0] = 'r'
	}
	if e.Perm&PermW != 0 {
		p[1] = 'w'
	}
	if e.Perm&PermX != 0 {
		p[2] = 'x'
	}
	switch e.Tag {
	case TagUserObj:
		return "user::" + string(p[:])
	case TagUser:
		return fmt.Sprintf("user:%d:%s", e.ID, p[:])
	case TagGroupObj:
		return "group::" + string(p[:])
	case TagGroup:
		return fmt.Sprintf("group:%d:%s", e.ID, p[:])
	case TagMask:
		return "mask::" + string(p[:])
	case TagOther:
		return "other::" + string(p[:])
	}
	return fmt.Sprintf("tag(%#x):%d:%s", uint16(e.Tag), e.ID, p[:])
}

// ACL is a set of entries. Canonical returns it in the kernel's order.
type ACL []ACLEntry

// Canonical returns a copy sorted by (tag, id), the order the kernel
// requires and returns.
func (a ACL) Canonical() ACL {
	out := append(ACL(nil), a...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tag != out[j].Tag {
			return out[i].Tag < out[j].Tag
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// String renders the canonical entry list.
func (a ACL) String() string {
	s := ""
	for i, e := range a.Canonical() {
		if i > 0 {
			s += ","
		}
		s += e.String()
	}
	return s
}

// Equal reports whether a and b hold exactly the same entries.
func (a ACL) Equal(b ACL) bool {
	x, y := a.Canonical(), b.Canonical()
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// ModelAFileACL returns the complete entry set of a disk or seed file:
// {user_obj::rw-, user:<uid>:<perm>, group_obj::---, mask::<perm>,
// other::---}. perm is PermR|PermW for disks and PermR for the seed.
func ModelAFileACL(uid uint32, perm uint16) ACL {
	return ACL{
		{Tag: TagUserObj, Perm: PermR | PermW},
		{Tag: TagUser, Perm: perm, ID: uid},
		{Tag: TagGroupObj},
		{Tag: TagMask, Perm: perm},
		{Tag: TagOther},
	}
}

// ModelADirACL returns the complete entry set of a binding directory:
// {user_obj::rwx, user:<uid>:--x, group_obj::---, mask::--x, other::---}.
func ModelADirACL(uid uint32) ACL {
	return ACL{
		{Tag: TagUserObj, Perm: PermR | PermW | PermX},
		{Tag: TagUser, Perm: PermX, ID: uid},
		{Tag: TagGroupObj},
		{Tag: TagMask, Perm: PermX},
		{Tag: TagOther},
	}
}

// validate checks that a is a complete model-A shape: exactly one of each of
// user_obj, group_obj, mask and other, exactly one named user, no group
// entries, zero ids on unnamed entries, and permissions within rwx.
func (a ACL) validate() error {
	var n [0x21]int
	named := 0
	for _, e := range a {
		if e.Perm > 7 {
			return fmt.Errorf("%w: permission bits %#x", ErrACLMalformed, e.Perm)
		}
		switch e.Tag {
		case TagUserObj, TagGroupObj, TagMask, TagOther:
			if e.ID != 0 {
				return fmt.Errorf("%w: id on %s", ErrACLMalformed, e)
			}
			n[e.Tag]++
		case TagUser:
			named++
		default:
			return fmt.Errorf("%w: tag %#x", ErrACLMalformed, uint16(e.Tag))
		}
	}
	for _, t := range []ACLTag{TagUserObj, TagGroupObj, TagMask, TagOther} {
		if n[t] != 1 {
			return fmt.Errorf("%w: need exactly one entry of tag %#x, have %d", ErrACLMalformed, uint16(t), n[t])
		}
	}
	if named != 1 {
		return fmt.Errorf("%w: need exactly one named user, have %d", ErrACLMalformed, named)
	}
	return nil
}

// EncodeACL encodes a in the system.posix_acl_access xattr format, in
// canonical order.
func EncodeACL(a ACL) []byte {
	c := a.Canonical()
	buf := make([]byte, aclHdrSize+aclEntrySz*len(c))
	binary.LittleEndian.PutUint32(buf, aclVersion)
	for i, e := range c {
		o := aclHdrSize + i*aclEntrySz
		binary.LittleEndian.PutUint16(buf[o:], uint16(e.Tag))
		binary.LittleEndian.PutUint16(buf[o+2:], e.Perm)
		id := e.ID
		if e.Tag != TagUser && e.Tag != TagGroup {
			id = aclUndefID
		}
		binary.LittleEndian.PutUint32(buf[o+4:], id)
	}
	return buf
}

// DecodeACL decodes the system.posix_acl_access xattr format. It rejects a
// wrong version, a truncated or oversized buffer and unknown tags.
func DecodeACL(b []byte) (ACL, error) {
	if len(b) < aclHdrSize || len(b) > aclMaxBytes || (len(b)-aclHdrSize)%aclEntrySz != 0 {
		return nil, fmt.Errorf("%w: length %d", ErrACLMalformed, len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != aclVersion {
		return nil, fmt.Errorf("%w: version %d", ErrACLMalformed, v)
	}
	n := (len(b) - aclHdrSize) / aclEntrySz
	out := make(ACL, 0, n)
	for i := 0; i < n; i++ {
		o := aclHdrSize + i*aclEntrySz
		e := ACLEntry{
			Tag:  ACLTag(binary.LittleEndian.Uint16(b[o:])),
			Perm: binary.LittleEndian.Uint16(b[o+2:]),
			ID:   binary.LittleEndian.Uint32(b[o+4:]),
		}
		switch e.Tag {
		case TagUserObj, TagGroupObj, TagMask, TagOther:
			e.ID = 0
		case TagUser, TagGroup:
		default:
			return nil, fmt.Errorf("%w: tag %#x", ErrACLMalformed, uint16(e.Tag))
		}
		out = append(out, e)
	}
	return out, nil
}
