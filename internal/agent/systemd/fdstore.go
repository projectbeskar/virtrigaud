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

package systemd

import (
	"errors"
	"os"
)

// maxFDNameLen is systemd's bound of a descriptor name.
const maxFDNameLen = 255

// ErrNoFDStore is returned when the process has no notification socket, so
// no descriptor can be kept in systemd's store.
var ErrNoFDStore = errors.New("no systemd notification socket: the file descriptor store is not available")

// NamedFD is a descriptor systemd passed at start (from its file
// descriptor store), with the name it was stored under.
type NamedFD struct {
	// Name is the descriptor's FDNAME ("unknown" when systemd gave none).
	Name string
	// File is the descriptor, close-on-exec.
	File *os.File
}

// ValidFDName reports whether name can name a stored descriptor: 1 to 255
// printable ASCII characters, no colon (the LISTEN_FDNAMES separator).
func ValidFDName(name string) bool {
	if name == "" || len(name) > maxFDNameLen {
		return false
	}
	for _, c := range []byte(name) {
		if c <= ' ' || c >= 0x7f || c == ':' {
			return false
		}
	}
	return true
}
