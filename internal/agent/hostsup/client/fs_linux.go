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

package client

import (
	"context"
	"fmt"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/label"
)

// Target names an inode under a pool for a filesystem verb: the pool, the
// path below the pool root, and the inode's identity as the agent read it
// on its own descriptor. The helper opens the path itself and acts only
// when it finds that same inode; it never receives the agent's descriptor.
type Target struct {
	// Pool is the pool's name.
	Pool string
	// Rel is the path below the pool root.
	Rel string
	// Dev is the device (unix.Mkdev of the major and minor numbers).
	Dev uint64
	// Ino is the inode number.
	Ino uint64
	// BtimeNs is the birth time in nanoseconds since the epoch.
	BtimeNs int64
	// Kind is fsverb.KindDir or fsverb.KindFile.
	Kind uint32
}

// FS is the filesystem role of the host helper, as the agent uses it.
type FS interface {
	// SetProjectQuota gives the binding directory t the project id and a
	// hard limit of hardBytes (rounded up to 512-byte blocks; 0 is
	// refused). It is idempotent.
	SetProjectQuota(ctx context.Context, t Target, projectID uint32, hardBytes uint64) error
	// ClearProjectQuota makes the project id of the directory t unlimited.
	// The caller releases the id for reuse only once the directory and
	// every file of the id are gone, so a new binding never inherits their
	// usage.
	ClearProjectQuota(ctx context.Context, t Target, projectID uint32) error
	// Relabel sets the label k on the staged VM file or directory t.
	Relabel(ctx context.Context, t Target, k label.Key) error
}

// Client is the agent's FS.
var _ FS = (*Client)(nil)

// pbTarget is t on the wire.
func pbTarget(t Target) *pb.Target {
	return &pb.Target{Pool: t.Pool, Rel: t.Rel, Dev: t.Dev, Ino: t.Ino, BtimeNs: t.BtimeNs, Kind: t.Kind}
}

// SetProjectQuota implements FS.
func (c *Client) SetProjectQuota(ctx context.Context, t Target, projectID uint32, hardBytes uint64) error {
	_, err := c.call(ctx, role.FS, &pb.Request{Verb: &pb.Request_SetQuota{SetQuota: &pb.SetProjectQuota{
		Target: pbTarget(t), ProjectId: projectID, HardBytes: hardBytes,
	}}})
	if err != nil {
		return fmt.Errorf("set project quota %d on %s:%s: %w", projectID, t.Pool, t.Rel, err)
	}
	return nil
}

// ClearProjectQuota implements FS.
func (c *Client) ClearProjectQuota(ctx context.Context, t Target, projectID uint32) error {
	_, err := c.call(ctx, role.FS, &pb.Request{Verb: &pb.Request_ClearQuota{ClearQuota: &pb.ClearProjectQuota{
		Target: pbTarget(t), ProjectId: projectID,
	}}})
	if err != nil {
		return fmt.Errorf("clear project quota %d on %s:%s: %w", projectID, t.Pool, t.Rel, err)
	}
	return nil
}

// Relabel implements FS. Only the label's type and categories travel; the
// helper renders the context from its own configuration.
func (c *Client) Relabel(ctx context.Context, t Target, k label.Key) error {
	var typ pb.LabelType
	switch k.Type {
	case label.TypeVMImage:
		typ = pb.LabelType_LABEL_TYPE_VM_IMAGE
	case label.TypeVMDir:
		typ = pb.LabelType_LABEL_TYPE_VM_DIR
	default:
		return fmt.Errorf("relabel %s:%s: %w", t.Pool, t.Rel, label.ErrInvalid)
	}
	_, err := c.call(ctx, role.FS, &pb.Request{Verb: &pb.Request_Relabel{Relabel: &pb.Relabel{
		Target: pbTarget(t), Type: typ, C1: uint32(k.C1), C2: uint32(k.C2),
	}}})
	if err != nil {
		return fmt.Errorf("relabel %s:%s: %w", t.Pool, t.Rel, err)
	}
	return nil
}
