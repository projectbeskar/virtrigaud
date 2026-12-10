//go:build virtrigaud_dev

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
	"context"
	"crypto/sha256"
	"os"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/fsx"
)

// Format is an image's source format.
type Format string

// The formats. Raw images are published as downloaded; qcow2 images are
// converted to raw through the confined converter (Options.Converter), and
// refused when none is configured.
const (
	// FormatRaw is a raw disk image.
	FormatRaw Format = "raw"
	// FormatQCOW2 is a qcow2 image, converted to raw before it is published
	// (refused without a converter).
	FormatQCOW2 Format = "qcow2"
)

// code is the format's byte in a cache key.
func (f Format) code() (byte, bool) {
	switch f {
	case FormatRaw:
		return 1, true
	case FormatQCOW2:
		return 2, true
	}
	return 0, false
}

// formatOf is the inverse of code.
func formatOf(c byte) (Format, bool) {
	switch c {
	case 1:
		return FormatRaw, true
	case 2:
		return FormatQCOW2, true
	}
	return "", false
}

// supported reports whether images of the format can be published: raw
// always, qcow2 only with a converter.
func (f Format) supported(converter bool) bool {
	return f == FormatRaw || (f == FormatQCOW2 && converter) || guard.Off(guard.CacheFormatCheck)
}

// Converter is the confined image converter (qcow2 to raw): qemu-img run as
// a helper workload in a per-operation helper leaf (*helper.Converter
// satisfies it). An error for which an ImageRefused() bool method in its
// chain answers true refuses the image itself; any other error is a failure
// of the converter.
type Converter interface {
	// Info runs the pre-check of the qcow2 source src (read-only,
	// agent-owned, mode 0600, on pool) for the operation op and returns
	// the image's virtual size, at most maxVirtual.
	Info(ctx context.Context, op [16]byte, pool string, src *os.File, maxVirtual uint64) (uint64, error)
	// Convert converts src into out (read-write, agent-owned, mode 0600,
	// pre-sized to size). On any error the output is discarded.
	Convert(ctx context.Context, op [16]byte, pool string, src, out *os.File, size uint64) error
	// Kill kills the operation's helper leaf, waits until it is empty and
	// removes it: with a nil error no helper process of the operation
	// remains, and what it wrote may be removed.
	Kill(ctx context.Context, op [16]byte) error
}

// Request names the image a requester needs in a pool's cache.
type Request struct {
	// Pool is the pool name.
	Pool string
	// URL is the source URL. It is held in memory only: never logged,
	// recorded or returned in an error.
	URL string
	// Digest is the SHA-256 digest of the source bytes.
	Digest [sha256.Size]byte
	// Format is the source format.
	Format Format
}

// Waiter is how a requester gives up what it holds while it waits for a
// download another goroutine runs, and takes it back afterwards. A disk
// preparation step holds a storage-operation slot and its binding lock;
// holding them across a download would let image downloads starve every
// other storage operation. Release is called before the wait and Reacquire
// once after it (in the requester's own order: slot, then binding lock).
// Reacquire is where the requester re-checks what may have changed while it
// held nothing (its operation still runnable, its binding not tombstoned).
// The requester's intent record, which names the digest, keeps the entry
// pinned against eviction meanwhile.
type Waiter interface {
	// Release gives up the requester's slot and lock.
	Release()
	// Reacquire takes them back. When it fails, the requester holds
	// neither.
	Reacquire(ctx context.Context) error
}

// Pools is what the cache needs from the pool layer; *pool.Manager
// satisfies it.
type Pools interface {
	// Root returns the root of a pool storage work may run on: a ready
	// pool, or with recovery true a pool whose recovery is running.
	Root(name string, recovery bool) (*fsx.Root, error)
	// Locked runs fn under the pool mutex.
	Locked(name string, fn func() error) error
	// Space reports the pool filesystem's free and total bytes.
	Space(name string) (free, total uint64, err error)
	// RecordFault latches and records an fsync or I/O error on the pool.
	RecordFault(ctx context.Context, name string, ref opstore.OpRef, cause error) error
}

// AuditEvent is one audit record of the cache. It never holds a URL, a
// header or a path; digests, operation ids and allow-list entry ids are
// fine.
type AuditEvent struct {
	// Event is cache_published, cache_hit, cache_evicted, cache_corrupt,
	// cache_unexplained_entry, cache_publish_not_performed,
	// cache_publish_held, cache_recovered.
	Event string
	// Pool is the pool name.
	Pool string
	// Op is the internal operation id in hex, when there is one.
	Op string
	// Digest is the image digest in hex, when known.
	Digest string
	// Format is the image format, when known.
	Format string
	// Source is the allow-list entry id of a download.
	Source string
	// Reason is the closed reason of a failure.
	Reason string
	// Detail qualifies the event; never a secret.
	Detail string
}

// Defaults of Options.
const (
	// DefaultFetchLimit is the per-pool limit of concurrent downloads.
	DefaultFetchLimit = 4
	// DefaultAbandonGrace is how long a download may run with nobody
	// waiting for it.
	DefaultAbandonGrace = 5 * time.Minute
	// DefaultHeadroomBytes is the free space a download must leave.
	DefaultHeadroomBytes uint64 = 1 << 30
	// DefaultLowWatermarkPercent is the free-space share below which
	// eviction runs whatever the cache's size.
	DefaultLowWatermarkPercent = 5
	// DefaultScrubBytesPerSecond is the deep scrub's read rate.
	DefaultScrubBytesPerSecond = 50 << 20
	// DefaultMaxVirtualBytes caps the virtual size of a converted image
	// (256 GiB): above common cloud images' virtual sizes (a few GiB to
	// tens of GiB; a VM's root disk grows beyond its image at create), and
	// small enough that the output reservation a conversion takes stays a
	// fraction of a typical pool.
	DefaultMaxVirtualBytes uint64 = 256 << 30
)

// Options configure a Cache.
type Options struct {
	// Journal is the agent's store, opened with the storage buckets.
	Journal *journal.Store
	// Pools is the pool layer.
	Pools Pools
	// Fetcher downloads images; its allow-list decides what may be
	// fetched.
	Fetcher *Fetcher
	// Converter converts qcow2 images to raw; nil refuses qcow2 images
	// (IMAGE_FORMAT_UNSUPPORTED). Recovery also kills, through it, the
	// helper of a conversion a crash interrupted before it removes what the
	// conversion wrote; without it such an operation is left open (the
	// pool's recovery fails) rather than cleaned up behind a helper that may
	// still run.
	Converter Converter
	// MaxVirtualBytes caps the virtual size of a converted image; 0 means
	// DefaultMaxVirtualBytes.
	MaxVirtualBytes uint64
	// AgentUID is the agent's user id, the owner of every cache file; a
	// negative value means the effective uid.
	AgentUID int
	// FetchLimit bounds concurrent downloads per pool; 0 means
	// DefaultFetchLimit.
	FetchLimit int
	// AbandonGrace is how long a download runs with no waiter before it is
	// abandoned; 0 means DefaultAbandonGrace.
	AbandonGrace time.Duration
	// PublishDeadline bounds one publish; 0 means DefaultPublishDeadline:
	// the fetcher's DefaultTotalTimeout for its cap, plus, with a Converter,
	// the conversion and hash of MaxVirtualBytes.
	PublishDeadline time.Duration
	// HeadroomBytes is the free space a download must leave beyond its
	// reservation; 0 means DefaultHeadroomBytes.
	HeadroomBytes uint64
	// LowWatermarkPercent is the free-space share below which eviction
	// runs; 0 means DefaultLowWatermarkPercent.
	LowWatermarkPercent int
	// ScrubBytesPerSecond is the deep scrub's read rate; 0 means
	// DefaultScrubBytesPerSecond.
	ScrubBytesPerSecond int64
	// Audit receives every audit event; nil drops them (the log keeps
	// them).
	Audit func(AuditEvent)
	// Log is the logger.
	Log logr.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}
