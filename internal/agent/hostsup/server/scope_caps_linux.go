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

package server

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// WithRoleCapabilities runs fn with role r's permitted capabilities raised
// to effective on every thread, and clears the effective set again before
// it returns. The scope role uses it only to start the anchor under the
// anchor's uid (a uid change needs CAP_SETUID and CAP_SETGID effective in
// the forking thread); everything else it does runs with no capability
// effective. It needs a build without cgo.
func WithRoleCapabilities(r role.Role, fn func() error) error {
	if CgoEnabled {
		return ErrCgo
	}
	mask := role.CapMask(r)
	if err := setCaps(mask, mask); err != nil {
		return fmt.Errorf("raise the role's capabilities: %w", err)
	}
	ferr := fn()
	if err := ClearEffective(mask); err != nil {
		return errors.Join(ferr, fmt.Errorf("clear the effective capabilities again: %w", err))
	}
	return ferr
}

// setCaps sets the permitted and effective sets of every thread.
func setCaps(permitted, effective uint64) error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{
		{Permitted: uint32(permitted), Effective: uint32(effective)},             // #nosec G115 -- the low 32 capability bits
		{Permitted: uint32(permitted >> 32), Effective: uint32(effective >> 32)}, // #nosec G115 -- the high 32 capability bits
	}
	// #nosec G103 -- capset(2) takes pointers to its header and data; both outlive the call.
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if errno != 0 {
		return fmt.Errorf("capset: %w", errno)
	}
	return nil
}
