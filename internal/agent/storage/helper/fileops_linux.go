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

package helper

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Mode bits of the ACL lifecycle.
const (
	// agentOnlyMode is the mode a file returns to after a run.
	agentOnlyMode = 0o600
	// modeTypeMask and modeRegular are S_IFMT and S_IFREG.
	modeTypeMask = unix.S_IFMT
	modeRegular  = unix.S_IFREG
	// maxACLBytes bounds an access ACL read.
	maxACLBytes = 4096
)

// osFileOps are the real descriptor calls: the access ACL xattr on the
// descriptor (an owner needs no capability for any of them), fchmod, fstat,
// fsync and the descriptor's access mode.
func osFileOps() fileOps {
	return fileOps{
		setACL: func(fd int, b []byte) error {
			return unix.Fsetxattr(fd, fsx.XattrACLAccess, b, 0)
		},
		getACL: func(fd int) ([]byte, error) {
			buf := make([]byte, maxACLBytes)
			n, err := unix.Fgetxattr(fd, fsx.XattrACLAccess, buf)
			if errors.Is(err, unix.ENODATA) {
				return nil, fsx.ErrNoAttr
			}
			if err != nil {
				return nil, fmt.Errorf("read the access ACL: %w", err)
			}
			return buf[:n], nil
		},
		removeACL: func(fd int) error {
			err := unix.Fremovexattr(fd, fsx.XattrACLAccess)
			if errors.Is(err, unix.ENODATA) {
				return fsx.ErrNoAttr
			}
			return err
		},
		fchmod: func(fd int, mode uint32) error { return unix.Fchmod(fd, mode) },
		fstat: func(fd int) (fileInfo, error) {
			var st unix.Stat_t
			if err := unix.Fstat(fd, &st); err != nil {
				return fileInfo{}, err
			}
			return fileInfo{mode: st.Mode, uid: st.Uid, nlink: st.Nlink, dev: st.Dev, ino: st.Ino, size: st.Size}, nil
		},
		fsync: unix.Fsync,
		pread: unix.Pread,
		accMode: func(fd int) (int, error) {
			fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0) // #nosec G115 -- a descriptor number
			if err != nil {
				return 0, err
			}
			return fl & unix.O_ACCMODE, nil
		},
		euid: os.Geteuid,
	}
}
