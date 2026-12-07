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

package ktest

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
	"testing"
)

// TestMain marks every descriptor above stderr close-on-exec before any test
// starts the launcher. The test process may inherit descriptors without
// close-on-exec from whatever started it (CI runners do), and Go passes those
// on to its children; the launcher rightly refuses an incoming layout with
// descriptors it was not given, so the harness must hand it only the ones it
// means to.
func TestMain(m *testing.M) {
	if err := closeInheritedOnExec(); err != nil {
		fmt.Fprintln(os.Stderr, "ktest:", err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

// closeInheritedOnExec sets FD_CLOEXEC on every open descriptor above 2.
func closeInheritedOnExec() error {
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return fmt.Errorf("list descriptors: %w", err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return fmt.Errorf("list descriptors: %w", err)
	}
	for _, n := range names {
		fd, err := strconv.Atoi(n)
		if err != nil || fd <= 2 {
			continue
		}
		// The directory's own descriptor is closed by now; marking a closed
		// descriptor fails harmlessly.
		syscall.CloseOnExec(fd)
	}
	return nil
}
