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
)

// MarkerFileMode is the base mode of a pre-allocated marker file.
const MarkerFileMode = 0o600

// PreallocateMarker creates the next marker file name under dir exclusively
// (mode 0600), reserves size bytes of space without changing its apparent
// size (fallocate with KEEP_SIZE) and fsyncs the file. Writing the marker
// into it with WritePrealloc then needs no new allocation, so the epoch bump
// cannot fail for lack of space. The directory entry becomes durable with
// the later RenameDurable. A failure here is the caller's low-space signal.
//
// The guarantee holds on filesystems that overwrite in place (ext4, XFS
// without a shared extent). On a copy-on-write filesystem an overwrite may
// still allocate, which is one reason pools are limited to ext4 and XFS.
func PreallocateMarker(dir *File, name string, size int64) (*File, error) {
	f, err := ReserveMarker(dir, name, size)
	if err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("sync pre-allocated marker %q: %w", name, err)
	}
	return f, nil
}

// ReserveMarker is PreallocateMarker without the final fsync: it creates the
// file exclusively and reserves size bytes with fallocate (KEEP_SIZE). The
// caller fsyncs the returned handle itself, so that the fsync is a durability
// point of its own that the caller can name.
func ReserveMarker(dir *File, name string, size int64) (*File, error) {
	f, err := dir.CreateFile(name, MarkerFileMode)
	if err != nil {
		return nil, fmt.Errorf("create marker %q: %w", name, err)
	}
	if err := f.Allocate(0, size, true); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("pre-allocate marker %q: %w", name, err)
	}
	f.prealloc.Store(size)
	return f, nil
}

// WritePrealloc writes data at offset 0 of a file returned by
// PreallocateMarker (a pwrite into reserved space), then fsyncs it. It
// refuses data longer than the reservation (ErrNotPreallocated) or a file
// not pre-allocated through this handle.
func (f *File) WritePrealloc(data []byte) error {
	if err := f.WriteReserved(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync marker: %w", err)
	}
	return nil
}

// WriteReserved is WritePrealloc without the final fsync: it writes data at
// offset 0 into the reservation made by ReserveMarker or PreallocateMarker.
// The caller fsyncs the handle before it relies on the content.
func (f *File) WriteReserved(data []byte) error {
	limit := f.prealloc.Load()
	if limit == 0 || int64(len(data)) > limit {
		return fmt.Errorf("%w: %d bytes into a %d byte reservation", ErrNotPreallocated, len(data), limit)
	}
	if err := f.r.latch.Check(); err != nil {
		return err
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		return fmt.Errorf("write marker: %w", err)
	}
	return nil
}
