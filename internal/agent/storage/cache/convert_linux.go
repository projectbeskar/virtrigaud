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

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// hashChunk is the read size of a converted image's hash.
const hashChunk = 1 << 20

// errNoConverter: an operation may have run a conversion helper, and no
// converter is configured to kill it.
var errNoConverter = errors.New("a conversion helper may run for this operation and no converter is configured to kill it")

// errNotAgentOnly: a converted image still grants access beyond the agent.
var errNotAgentOnly = errors.New("a converted image is not agent-only")

// imageRefused reports whether err refuses the image itself (the
// converter's refusal, as opposed to its failure).
func imageRefused(err error) bool {
	var r interface{ ImageRefused() bool }
	return errors.As(err, &r) && r.ImageRefused()
}

// opKey returns an operation id as the converter takes it.
func opKey(id []byte) [16]byte {
	var k [16]byte
	copy(k[:], id)
	return k
}

// mayRunHelper reports whether a publish operation may have run a
// conversion helper: every one whose record does not say it is raw.
func mayRunHelper(op *pb.StorageOp) bool {
	return op.GetTarget().GetFormat() != string(FormatRaw)
}

// killHelper kills the publish operation's helper leaf through the
// converter and waits until it is empty: only then may anything the
// conversion wrote be removed. Without a converter nothing can kill it, and
// the error keeps the staging in place.
func (c *Cache) killHelper(ctx context.Context, id []byte) error {
	if c.o.Converter == nil {
		return errNoConverter
	}
	c.trace("kill-helper:" + opName(id))
	if err := c.o.Converter.Kill(ctx, opKey(id)); err != nil {
		return fmt.Errorf("kill the conversion helper: %w", err)
	}
	return nil
}

// convertImage converts the downloaded qcow2 source (dir/source.part) to
// dir/image.raw through the confined converter: the info pre-check (the
// image's virtual size, capped), the output's space reserved, the output
// created agent-only and pre-sized, the conversion, and the source removed.
// It returns the output, open read-write. On any error the caller discards
// the staging, killing the operation's helper leaf first.
func (c *Cache) convertImage(ctx context.Context, p *pub, dir *fsx.File) (*fsx.File, error) {
	src, err := dir.OpenFile(partName, unix.O_RDONLY|unix.O_NOFOLLOW)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	srcOS, err := src.Dup()
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcOS.Close() }()
	op := opKey(p.id)
	// From the first spawn on, a helper process of the operation may hold
	// its files: every discard kills the leaf first.
	p.helper = true
	virtual, err := c.o.Converter.Info(ctx, op, p.pool, srcOS, c.o.MaxVirtualBytes)
	if err != nil {
		return nil, c.converterError(err)
	}
	if virtual == 0 || virtual > c.o.MaxVirtualBytes {
		return nil, fail(ReasonFormatUnsupported, "")
	}
	if !guard.Off(guard.CacheConvertReservesOutput) {
		// The raw output may take up to its virtual size; its space is
		// reserved beyond the download's until the conversion ends (the
		// written blocks are then part of the pool's used space).
		_, release, err := c.reserve(p.pool, virtual)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if c.crashAt("publish-converting") {
		return nil, errCrashed
	}
	out, err := dir.CreateFile(imageName, 0o600)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = out.Close()
		}
	}()
	if err := out.Truncate(int64(virtual)); err != nil { // #nosec G115 -- at most MaxVirtualBytes
		return nil, err
	}
	outOS, err := out.Dup()
	if err != nil {
		return nil, err
	}
	err = c.o.Converter.Convert(ctx, op, p.pool, srcOS, outOS, virtual)
	_ = outOS.Close()
	if err != nil {
		return nil, c.converterError(err)
	}
	// The source is not published: the entry holds the raw image only.
	if err := dir.Unlink(partName, false); err != nil {
		return nil, err
	}
	keep = true
	return out, nil
}

// converterError maps a converter error: a refusal of the image is
// IMAGE_FORMAT_UNSUPPORTED; anything else is the converter's failure.
func (c *Cache) converterError(err error) error {
	if imageRefused(err) {
		c.o.Log.Info("image cache conversion refused the image", "reason", err.Error())
		return fail(ReasonFormatUnsupported, "")
	}
	return fmt.Errorf("image conversion: %w", err)
}

// agentOnly verifies, on the image's own descriptor, that it carries no
// access or default ACL, grants nothing to the group or others, is owned by
// the agent and has one link: the publish-time check of a converted image,
// which a helper workload's slot uid could reach while it ran.
func (c *Cache) agentOnly(f *fsx.File) error {
	if guard.Off(guard.CacheConvertedACLCheck) {
		return nil
	}
	if _, err := f.ReadACL(); !errors.Is(err, fsx.ErrNoAttr) {
		return fmt.Errorf("%w: an access ACL is present (%v)", errNotAgentOnly, err)
	}
	if err := f.RefuseDefaultACL(); err != nil {
		return fmt.Errorf("%w: %w", errNotAgentOnly, err)
	}
	st, err := f.Statx()
	if err != nil {
		return err
	}
	switch {
	case st.Perm()&0o077 != 0:
		return fmt.Errorf("%w: mode %o", errNotAgentOnly, st.Perm())
	case int(st.UID) != c.o.AgentUID:
		return fmt.Errorf("%w: owned by uid %d", errNotAgentOnly, st.UID)
	case st.Nlink != 1:
		return fmt.Errorf("%w: %d links", errNotAgentOnly, st.Nlink)
	}
	return nil
}

// hashImage returns the SHA-256 of a converted image, read to its end (not
// paced: it runs once, inside the publish).
func hashImage(ctx context.Context, f *fsx.File) ([]byte, error) {
	h := sha256.New()
	buf := make([]byte, hashChunk)
	var off int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		k, err := f.ReadAt(buf, off)
		if k > 0 {
			_, _ = h.Write(buf[:k])
			off += int64(k)
		}
		if errors.Is(err, io.EOF) || (err == nil && k == 0) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read a converted image: %w", err)
		}
	}
	return h.Sum(nil), nil
}

// rollForwardDigest returns the digest of the raw image a recovered
// publish publishes, and whether the file at rel below root (already
// verified against its recorded identity) may be rolled forward: a raw
// image's is its source digest; a converted image's is the raw digest its
// publishing record holds, and the file is rolled forward only when its hash
// matches it (a record without one never matches). The bytes on the pool are
// never trusted alone.
func (c *Cache) rollForwardDigest(ctx context.Context, root *fsx.Root, rel string, p *pub) ([]byte, bool, error) {
	if p.rec.GetTarget().GetFormat() == string(FormatRaw) {
		return p.rec.GetTarget().GetDigest(), true, nil
	}
	want := p.rec.GetRawSha256()
	f, err := root.OpenFile(rel, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, false, fmt.Errorf("open a staged cache image: %w", err)
	}
	defer func() { _ = f.Close() }()
	got, err := hashImage(ctx, f)
	if err != nil {
		return nil, false, err
	}
	if guard.Off(guard.CacheRollForwardRawDigest) {
		return got, true, nil
	}
	if len(want) != sha256.Size || !bytes.Equal(got, want) {
		c.o.Log.Info("image cache recovery: a staged converted image does not match its recorded digest", "pool", p.pool, "op", p.op)
		return nil, false, nil
	}
	return got, true, nil
}
