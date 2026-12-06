//go:build linux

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

package fsident

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// TestHostOps: the real reads run on a test directory; an arbitrary UUID is
// never proved.
func TestHostOps(t *testing.T) {
	fd, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	_, err = Verify(fd, "tmpfs", "00000000-0000-0000-0000-000000000001", HostOps())
	if err == nil {
		t.Fatal("a test directory proved an arbitrary UUID")
	}
	if !errors.Is(err, ErrMismatch) && !errors.Is(err, ErrUnsupported) {
		t.Errorf("unexpected error %v", err)
	}
}
