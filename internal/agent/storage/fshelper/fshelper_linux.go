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

// Package fshelper connects the agent's local storage to the host helper's
// filesystem role (development builds only): a Labeler that has the helper
// set a VM file's security label, and the project quota calls of a binding
// directory. The agent holds no relabel or quota privilege of its own.
//
// Each call names the inode by its pool and path, with the identity the
// agent reads on its own descriptor (device, inode, birth time, kind); the
// helper opens the path itself and acts only on that same inode. The agent
// never passes its descriptor, which would share its open file description
// and with it its locks. The caller holds the binding's lock across the
// call, so nothing of the agent's races it.
package fshelper

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/fsverb"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// ErrKind is returned for an inode that is neither a directory nor a regular
// file.
var ErrKind = errors.New("fshelper: not a directory or a regular file")

// Relabeler is the helper call a Labeler uses (client.Client in the agent).
type Relabeler interface {
	// Relabel has the helper set the label k on the inode t.
	Relabel(ctx context.Context, t client.Target, k label.Key) error
}

// Labeler is an fsx.Labeler whose Apply asks the helper to set the label
// and then checks it on the agent's own descriptor; Verify reads the label
// on the descriptor and compares it by meaning. Map must be the label map
// of the helper configuration the helper runs with (the client's
// IDENTIFY checks the configuration digest).
type Labeler struct {
	// Helper sets labels.
	Helper Relabeler
	// Map renders and compares labels.
	Map label.Map
}

var _ fsx.Labeler = (*Labeler)(nil)

// Apply implements fsx.Labeler.
func (l *Labeler) Apply(ctx context.Context, f *fsx.File, at fsx.Location, k label.Key) error {
	if err := k.Check(l.Map); err != nil {
		return fmt.Errorf("label %s:%s: %w", at.Pool, at.Rel, err)
	}
	t, err := TargetOf(f, at)
	if err != nil {
		return err
	}
	if err := l.Helper.Relabel(ctx, t, k); err != nil {
		return err
	}
	if guard.Off(guard.FSHelperVerifyAfterRelabel) {
		return nil
	}
	return fsx.VerifyLabel(f, l.Map, k)
}

// Verify implements fsx.Labeler.
func (l *Labeler) Verify(f *fsx.File, k label.Key) error { return fsx.VerifyLabel(f, l.Map, k) }

// TargetOf names the inode of f, which is at at, for a helper call: its
// pool and path, and the device, inode, birth time and kind read on f. An
// inode without a birth time cannot be named.
func TargetOf(f *fsx.File, at fsx.Location) (client.Target, error) {
	// fsx.File.Statx already fails with fsx.ErrNoBtime when the kernel
	// reports no birth time; the zero time is refused here too, so a
	// garbage identity (the zero time's UnixNano is undefined) is never
	// sent.
	st, err := f.Statx()
	if err != nil {
		return client.Target{}, fmt.Errorf("name %s:%s for the helper: %w", at.Pool, at.Rel, err)
	}
	if st.Btime.IsZero() {
		return client.Target{}, fmt.Errorf("name %s:%s for the helper: %w", at.Pool, at.Rel, fsx.ErrNoBtime)
	}
	var kind uint32
	switch {
	case st.IsDir():
		kind = fsverb.KindDir
	case st.IsRegular():
		kind = fsverb.KindFile
	default:
		return client.Target{}, fmt.Errorf("%w: %s:%s", ErrKind, at.Pool, at.Rel)
	}
	return client.Target{Pool: at.Pool, Rel: at.Rel, Dev: unix.Mkdev(st.DevMajor, st.DevMinor), Ino: st.Ino,
		BtimeNs: st.Btime.UnixNano(), Kind: kind}, nil
}

// Quotas are the helper calls of project quotas (client.Client in the
// agent).
type Quotas interface {
	// SetProjectQuota and ClearProjectQuota are client.FS's.
	SetProjectQuota(ctx context.Context, t client.Target, projectID uint32, hardBytes uint64) error
	ClearProjectQuota(ctx context.Context, t client.Target, projectID uint32) error
}

// Quota sets and clears the project quota of binding directories through
// the helper.
type Quota struct {
	// Helper sets and clears quotas.
	Helper Quotas
}

// Set gives the binding directory d, at at, the project id and a hard limit
// of hardBytes. A staged directory gets it before any file is created in
// it; a grow raises the limit of a published one.
func (q Quota) Set(ctx context.Context, d *fsx.File, at fsx.Location, projectID uint32, hardBytes uint64) error {
	t, err := TargetOf(d, at)
	if err != nil {
		return err
	}
	return q.Helper.SetProjectQuota(ctx, t, projectID, hardBytes)
}

// Clear makes the project id of the directory d, at at, unlimited. The id
// may be reused only once d and every file of the id are gone (the trash
// directory holding them removed), or a new binding would inherit their
// usage.
func (q Quota) Clear(ctx context.Context, d *fsx.File, at fsx.Location, projectID uint32) error {
	t, err := TargetOf(d, at)
	if err != nil {
		return err
	}
	return q.Helper.ClearProjectQuota(ctx, t, projectID)
}
