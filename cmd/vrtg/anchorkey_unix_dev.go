//go:build virtrigaud_dev && unix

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

package main

import (
	"crypto/ecdsa"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// maxAnchorKeyBytes bounds the anchor key file.
const maxAnchorKeyBytes = 16 << 10

// readAnchorKey reads the anchor's key file: opened without following a
// symbolic link, then checked on the open descriptor (no race with a rename):
// a regular file owned by the current user, with mode 0600 or stricter. The
// key never appears in an error or the output.
func readAnchorKey(path string) (*ecdsa.PrivateKey, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- the operator-chosen anchor key file
	if err != nil {
		return nil, fmt.Errorf("%w: open the anchor key file (a symbolic link is refused): %w", errCertify, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat the anchor key file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: the anchor key file is not a regular file", errCertify)
	}
	if perm := fi.Mode().Perm(); perm&^0o600 != 0 {
		return nil, fmt.Errorf("%w: the anchor key file has mode %#o; use 0600 or stricter", errCertify, perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%w: the anchor key file is not owned by the current user", errCertify)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAnchorKeyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the anchor key file: %w", err)
	}
	if len(raw) > maxAnchorKeyBytes {
		return nil, fmt.Errorf("%w: the anchor key file is too large", errCertify)
	}
	key, err := custody.DecodeKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: the anchor key file: %w", errCertify, err)
	}
	return key, nil
}
