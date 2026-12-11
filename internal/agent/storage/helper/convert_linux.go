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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// DefaultMaxVirtualBytes is the largest virtual size of an image the
// converter accepts when its caller sets no cap (256 GiB).
const DefaultMaxVirtualBytes uint64 = 256 << 30

// Cluster sizes a qcow2 image may declare (qemu's own bounds): a power of
// two from 512 bytes to 2 MiB.
const (
	minClusterSize = 512
	maxClusterSize = 2 << 20
)

// qcow2FormatName is the format qemu-img info must report.
const qcow2FormatName = "qcow2"

// ErrInfoRefused reports that qemu-img's description of the source is not
// an image the converter accepts (a backing file, an external data file,
// encryption, a corrupt or dirty image, an odd cluster size, a virtual size
// of zero or above the cap), or that the description could not be read.
var ErrInfoRefused = errors.New("the image description is refused")

// ImageInfo is what the info pre-check keeps of qemu-img's description of a
// qcow2 source: fixed fields, never the text itself.
type ImageInfo struct {
	// VirtualSize is the image's virtual size in bytes: the size of the
	// raw output.
	VirtualSize uint64
	// ClusterSize is the image's cluster size in bytes.
	ClusterSize uint64
}

// Keys of the description whose presence refuses the image, compared in
// lower case: a backing chain at the top level (any key that starts with
// one of the prefixes), an external data file or encryption in the qcow2
// data.
var (
	refusedTopKeyPrefixes = []string{"backing", "full-backing"}
	refusedQcow2Keys      = []string{"data-file", "data-file-raw", "encrypt"}
)

// jsonObject decodes a JSON object into its members by exact key. Every
// field the check reads is taken from such a map by its exact, lower-case
// name (encoding/json would match a struct field case-insensitively), and an
// object with any key that is not all lower case is refused: qemu's
// descriptions use lower-case keys only, so a key that differs from a field
// only in case can neither be read as that field nor hide beside it.
func jsonObject(raw []byte) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%w: not a JSON object", ErrInfoRefused)
	}
	for k := range m {
		if strings.ToLower(k) != k {
			return nil, fmt.Errorf("%w: a key that is not lower case", ErrInfoRefused)
		}
	}
	return m, nil
}

// member decodes the member key of m into v; ok is false when it is absent.
func member(m map[string]json.RawMessage, key string, v any) (bool, error) {
	raw, ok := m[key]
	if !ok {
		return false, nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return true, fmt.Errorf("%w: %s has an unexpected type", ErrInfoRefused, key)
	}
	return true, nil
}

// hasKey reports whether m has a key that, in lower case, is one of keys or
// starts with one of prefixes.
func hasKey(m map[string]json.RawMessage, keys, prefixes []string) (string, bool) {
	for k := range m {
		lk := strings.ToLower(k)
		for _, want := range keys {
			if lk == want {
				return want, true
			}
		}
		for _, p := range prefixes {
			if strings.HasPrefix(lk, p) {
				return p, true
			}
		}
	}
	return "", false
}

// ParseInfo parses qemu-img info --output=json of a qcow2 source into fixed
// fields and refuses (ErrInfoRefused) anything that is not a plain qcow2
// image: a backing file (any backing key, in any case), an external data
// file, encryption, a corrupt or dirty image, a cluster size that is not a
// power of two from 512 bytes to 2 MiB, a virtual size of zero or above
// maxVirtual (0 means DefaultMaxVirtualBytes), or output cut at the runner's
// cap. Fields are read by their exact names only.
func ParseInfo(out []byte, maxVirtual uint64) (ImageInfo, error) {
	if maxVirtual == 0 {
		maxVirtual = DefaultMaxVirtualBytes
	}
	if len(out) == 0 || len(out) >= InfoStdoutCap {
		return ImageInfo{}, fmt.Errorf("%w: %d bytes of description", ErrInfoRefused, len(out))
	}
	top, err := jsonObject(out)
	if err != nil {
		return ImageInfo{}, err
	}
	if _, bad := hasKey(top, nil, refusedTopKeyPrefixes); bad {
		return ImageInfo{}, fmt.Errorf("%w: the image names a backing image", ErrInfoRefused)
	}
	var (
		format                     string
		encrypted, dirty           bool
		virtualSize, clusterSize   uint64
		hasVirtual, hasCluster, ok bool
		specRaw                    json.RawMessage
	)
	for _, f := range []struct {
		key string
		v   any
		ok  *bool
	}{
		{"format", &format, nil}, {"encrypted", &encrypted, nil}, {"dirty-flag", &dirty, nil},
		{"virtual-size", &virtualSize, &hasVirtual}, {"cluster-size", &clusterSize, &hasCluster},
		{"format-specific", &specRaw, &ok},
	} {
		got, err := member(top, f.key, f.v)
		if err != nil {
			return ImageInfo{}, err
		}
		if f.ok != nil {
			*f.ok = got
		}
	}
	switch {
	case format != qcow2FormatName:
		return ImageInfo{}, fmt.Errorf("%w: format %.32q", ErrInfoRefused, format)
	case encrypted:
		return ImageInfo{}, fmt.Errorf("%w: the image is encrypted", ErrInfoRefused)
	case dirty:
		return ImageInfo{}, fmt.Errorf("%w: the image is marked dirty", ErrInfoRefused)
	case !ok:
		return ImageInfo{}, fmt.Errorf("%w: no qcow2 description", ErrInfoRefused)
	}
	spec, err := jsonObject(specRaw)
	if err != nil {
		return ImageInfo{}, err
	}
	var specType string
	if _, err := member(spec, "type", &specType); err != nil {
		return ImageInfo{}, err
	}
	var dataRaw json.RawMessage
	if got, err := member(spec, "data", &dataRaw); err != nil || !got || specType != qcow2FormatName {
		return ImageInfo{}, errors.Join(fmt.Errorf("%w: no qcow2 description", ErrInfoRefused), err)
	}
	data, err := jsonObject(dataRaw)
	if err != nil {
		return ImageInfo{}, err
	}
	if k, bad := hasKey(data, refusedQcow2Keys, nil); bad {
		return ImageInfo{}, fmt.Errorf("%w: the image has %s", ErrInfoRefused, k)
	}
	var corrupt bool
	if _, err := member(data, "corrupt", &corrupt); err != nil {
		return ImageInfo{}, err
	}
	if corrupt {
		return ImageInfo{}, fmt.Errorf("%w: the image is marked corrupt", ErrInfoRefused)
	}
	if !hasCluster || clusterSize < minClusterSize || clusterSize > maxClusterSize || bits.OnesCount64(clusterSize) != 1 {
		return ImageInfo{}, fmt.Errorf("%w: cluster size", ErrInfoRefused)
	}
	if !hasVirtual || virtualSize == 0 {
		return ImageInfo{}, fmt.Errorf("%w: no virtual size", ErrInfoRefused)
	}
	if (virtualSize > maxVirtual || virtualSize > profile.MaxQemuImgOutputBytes) && !guard.Off(guard.ConvertVirtualSizeCap) {
		return ImageInfo{}, fmt.Errorf("%w: virtual size %d above the cap %d", ErrInfoRefused, virtualSize, maxVirtual)
	}
	return ImageInfo{VirtualSize: virtualSize, ClusterSize: clusterSize}, nil
}

// refusal marks an error that refuses the image itself (as opposed to a
// failure of the converter): the image's owner must fix it, a retry gets
// the same answer.
type refusal struct{ err error }

func (r refusal) Error() string { return r.err.Error() }

func (r refusal) Unwrap() error { return r.err }

// ImageRefused reports that the image itself is refused.
func (refusal) ImageRefused() bool { return true }

// ImageRefused reports whether err refuses the image itself (a source
// header or a description the converter does not accept, or qemu-img's own
// refusal of the image), not a failure of the converter.
func ImageRefused(err error) bool {
	var r interface{ ImageRefused() bool }
	return errors.As(err, &r) && r.ImageRefused()
}

// Converter converts qcow2 images to raw through the runner: the info
// pre-check, the conversion, and the kill of an operation's helper leaf
// that recovery runs before it removes anything a conversion wrote. Like the
// runner, it exists only next to the real fence and a pool gate.
type Converter struct {
	r *runner
}

// NewConverter returns a converter over the vmm helper, next to the real
// fence, that spawns only onto the pools gate allows. It refuses a missing
// helper, gate or fence (ErrNoHelper, ErrNoGate, ErrNoFence).
func NewConverter(h Helper, gate PoolGate, fence *vmmfence.Scope) (*Converter, error) {
	r, err := newRunner(h, gate, fence, osFileOps())
	if err != nil {
		return nil, err
	}
	return &Converter{r: r}, nil
}

// qemuImgExitedNonZero reports a workload that ran and said no itself (an
// exit status, not a signal), with nothing else wrong: for a pre-checked
// image, qemu-img's refusal of its content. When the run also failed to
// return the files to agent-only access (ErrACLResidue), saw a file's size
// change (ErrFileChanged) or could not kill or release its leaf (any error
// joined to the exit), the failure is the host's, not the image's.
func qemuImgExitedNonZero(res Result, err error) bool {
	if !errors.Is(err, ErrWorkloadFailed) || res.Signal != 0 || res.ExitCode == 0 {
		return false
	}
	if errors.Is(err, ErrACLResidue) || errors.Is(err, ErrFileChanged) {
		return false
	}
	var joined interface{ Unwrap() []error }
	return !errors.As(err, &joined) || guard.Off(guard.ConvertRefusalSoleError)
}

// Info runs the info pre-check of the qcow2 source src (opened read-only,
// agent-owned 0600, on pool) for the storage operation op and returns the
// image's virtual size. maxVirtual caps it (0: DefaultMaxVirtualBytes). An
// error for which ImageRefused is true refuses the image.
func (c *Converter) Info(ctx context.Context, op [16]byte, pool string, src *os.File, maxVirtual uint64) (uint64, error) {
	res, err := c.r.Run(ctx, Request{OpID: op, Pool: pool, Workload: QemuImgInfo, Format: qcow2SourceFormatID, Source: src})
	switch {
	case errors.Is(err, ErrSourceRefused), qemuImgExitedNonZero(res, err):
		return 0, refusal{err: err}
	case err != nil:
		return 0, err
	}
	if res.Stdout == nil {
		return 0, fmt.Errorf("%w: the description was not read to its end", ErrInfoRefused)
	}
	info, err := ParseInfo(bytes.TrimSpace(res.Stdout), maxVirtual)
	if err != nil {
		return 0, refusal{err: err}
	}
	return info.VirtualSize, nil
}

// Convert converts the qcow2 source src (opened read-only) into out (opened
// read-write, agent-owned 0600, pre-sized to size, the image's virtual size)
// for the storage operation op, on pool. On any error the output must be
// discarded; an error for which ImageRefused is true refuses the image.
func (c *Converter) Convert(ctx context.Context, op [16]byte, pool string, src, out *os.File, size uint64) error {
	if size > profile.MaxQemuImgOutputBytes {
		return refusal{err: fmt.Errorf("%w: output size %d", ErrBadRequest, size)}
	}
	res, err := c.r.Run(ctx, Request{OpID: op, Pool: pool, Workload: QemuImgConvert, Format: qcow2SourceFormatID,
		Source: src, Output: out, OutputSize: size})
	switch {
	case errors.Is(err, ErrSourceRefused), qemuImgExitedNonZero(res, err):
		return refusal{err: err}
	case err != nil:
		return err
	}
	return nil
}

// Kill kills the helper leaf of the storage operation op through the real
// fence, which waits until the leaf is empty and confirms it by the agent's
// own read, then removes the empty leaf. A nil error means no process of
// the operation's helpers remains: what they wrote may be removed. A leaf
// that does not exist is already gone.
func (c *Converter) Kill(ctx context.Context, op [16]byte) error {
	if err := c.r.fence.KillHelpers(ctx, op[:]); err != nil {
		return fmt.Errorf("kill the operation's helper leaf: %w", err)
	}
	gen, err := c.r.fence.Generation(ctx)
	if err != nil {
		return fmt.Errorf("remove the operation's helper leaf: %w", err)
	}
	leaf, err := layout.HelperLeafName(op[:])
	if err != nil {
		return err
	}
	if err := c.r.h.RemoveLeaf(ctx, gen, layout.KindHelper, leaf); err != nil {
		return fmt.Errorf("remove the operation's helper leaf: %w", err)
	}
	return nil
}
