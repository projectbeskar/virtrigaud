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
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Dup returns an *os.File on a duplicate of the handle's descriptor
// (close-on-exec), for code that takes an *os.File, such as the storage
// helper runner. The duplicate shares the open file description: its access
// mode, offset and locks. The caller closes it; closing it does not close
// the handle.
func (f *File) Dup() (*os.File, error) {
	fd, done, err := f.use()
	if err != nil {
		return nil, err
	}
	defer done()
	nfd, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3) // #nosec G115 -- a descriptor number
	if err != nil {
		return nil, fmt.Errorf("duplicate %q: %w", f.rel, err)
	}
	d := os.NewFile(uintptr(nfd), f.rel) // #nosec G115 -- a descriptor number
	if d == nil {
		_ = unix.Close(nfd)
		return nil, fmt.Errorf("duplicate %q: invalid descriptor", f.rel)
	}
	return d, nil
}
