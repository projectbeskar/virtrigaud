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

package pool

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"regexp"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// Marker file names and limits.
const (
	// MarkerName is the sealed pool marker at the pool root.
	MarkerName = ".vrtg-pool"
	// MarkerPartName is the pre-allocated next marker.
	MarkerPartName = ".vrtg-pool.part"
	// MaxMarkerSize bounds a marker, and the space pre-allocated for the
	// next one.
	MaxMarkerSize = 4096
	// MarkerVersion is the marker format version.
	MarkerVersion = 1
	// markerMode is the mode of a written marker: only the agent reads it.
	markerMode = 0o600
)

// ErrMarker reports a marker that does not decode, fails its seal or is not
// in canonical form.
var ErrMarker = errors.New("pool: invalid marker")

// Device identifies a block device: a kind (dm-uuid, md-uuid, wwn, nvme-eui,
// virtio-serial, serial, each optionally with a -part suffix) and its stable
// identifier.
type Device struct {
	// Kind names the kind of identifier.
	Kind string `json:"kind"`
	// ID is the identifier.
	ID string `json:"id"`
}

// Marker is the content of a pool's sealed marker.
type Marker struct {
	// PoolUUID is the pool's random identifier, set at registration and
	// kept by re-registration and adoption.
	PoolUUID string
	// PoolName is the configured pool name.
	PoolName string
	// HostID is the enrolled host identity that owns the pool.
	HostID string
	// FSType is xfs or ext4.
	FSType string
	// FSUUID is the filesystem UUID.
	FSUUID string
	// Device is the identity of the top-level device.
	Device Device
	// Epoch is the pool epoch.
	Epoch uint64
	// EnrolmentID is the enrolment of the operation that wrote this epoch
	// (16 zero bytes for an epoch written by an administration command).
	EnrolmentID []byte
	// OpID is the operation that wrote this epoch (empty for one written by
	// an administration command).
	OpID []byte
	// Step is the storage sub-key of that operation.
	Step uint16
	// JournalSeq is the chain position of that operation's last storage
	// record before its terminal.
	JournalSeq uint64
}

// markerWire is the canonical JSON form. Field order is the encoding order;
// integers are decimal strings.
type markerWire struct {
	V           int    `json:"v"`
	PoolUUID    string `json:"pool_uuid"`
	PoolName    string `json:"pool_name"`
	HostID      string `json:"host_id"`
	FSType      string `json:"fs_type"`
	FSUUID      string `json:"fs_uuid"`
	Device      Device `json:"device"`
	Epoch       uint64 `json:"epoch,string"`
	EnrolmentID string `json:"enrolment_id"`
	OpID        string `json:"op_id"`
	Step        uint16 `json:"step,string"`
	JournalSeq  uint64 `json:"journal_seq,string"`
}

type sealedWire struct {
	markerWire
	CRC string `json:"crc"`
}

var (
	hex32RE    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	poolNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	crcTable   = crc32.MakeTable(crc32.Castagnoli)
)

// zeroEnrolment is the enrolment id of an epoch written by an administration
// command.
var zeroEnrolment = make([]byte, 16)

func (m *Marker) wire() markerWire {
	enr := m.EnrolmentID
	if len(enr) == 0 {
		enr = zeroEnrolment
	}
	return markerWire{
		V: MarkerVersion, PoolUUID: m.PoolUUID, PoolName: m.PoolName, HostID: m.HostID,
		FSType: m.FSType, FSUUID: m.FSUUID, Device: m.Device, Epoch: m.Epoch,
		EnrolmentID: hex.EncodeToString(enr), OpID: hex.EncodeToString(m.OpID),
		Step: m.Step, JournalSeq: m.JournalSeq,
	}
}

func (m *Marker) validate() error {
	switch {
	case !hex32RE.MatchString(m.PoolUUID):
		return fmt.Errorf("%w: pool_uuid", ErrMarker)
	case !poolNameRE.MatchString(m.PoolName):
		return fmt.Errorf("%w: pool_name", ErrMarker)
	case m.HostID == "" || len(m.HostID) > 253:
		return fmt.Errorf("%w: host_id", ErrMarker)
	case m.FSType != fsXFS && m.FSType != fsExt4:
		return fmt.Errorf("%w: fs_type", ErrMarker)
	case m.FSUUID == "" || len(m.FSUUID) > 64:
		return fmt.Errorf("%w: fs_uuid", ErrMarker)
	case m.Device.Kind == "" || m.Device.ID == "" || len(m.Device.ID) > 512:
		return fmt.Errorf("%w: device", ErrMarker)
	case m.Epoch == 0:
		return fmt.Errorf("%w: epoch", ErrMarker)
	case len(m.EnrolmentID) != 0 && len(m.EnrolmentID) != 16:
		return fmt.Errorf("%w: enrolment_id", ErrMarker)
	case len(m.OpID) != 0 && len(m.OpID) != 16:
		return fmt.Errorf("%w: op_id", ErrMarker)
	}
	return nil
}

func canonicalJSON(w markerWire) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(w); err != nil {
		return nil, fmt.Errorf("encode marker: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// seal appends the CRC-32C of body (the canonical JSON without crc) as the
// last field.
func seal(body []byte) []byte {
	out := make([]byte, 0, len(body)+20)
	out = append(out, body[:len(body)-1]...)
	return fmt.Appendf(out, `,"crc":"%08x"}`, crc32.Checksum(body, crcTable))
}

// EncodeMarker returns the canonical, sealed encoding of m.
func EncodeMarker(m *Marker) ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	body, err := canonicalJSON(m.wire())
	if err != nil {
		return nil, err
	}
	out := seal(body)
	if len(out) > MaxMarkerSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrMarker, len(out))
	}
	return out, nil
}

// DecodeMarker decodes and verifies a sealed marker: known fields only, the
// seal, the canonical form (re-encoding gives the same bytes) and the field
// rules.
func DecodeMarker(b []byte) (*Marker, error) {
	if len(b) == 0 || len(b) > MaxMarkerSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrMarker, len(b))
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var w sealedWire
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMarker, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data", ErrMarker)
	}
	if w.V != MarkerVersion {
		return nil, fmt.Errorf("%w: version %d", ErrMarker, w.V)
	}
	body, err := canonicalJSON(w.markerWire)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(seal(body), b) && !guard.Off(guard.PoolMarkerSeal) {
		return nil, fmt.Errorf("%w: seal or canonical form", ErrMarker)
	}
	enr, err := hex.DecodeString(w.EnrolmentID)
	if err != nil || len(enr) != 16 {
		return nil, fmt.Errorf("%w: enrolment_id", ErrMarker)
	}
	op, err := hex.DecodeString(w.OpID)
	if err != nil {
		return nil, fmt.Errorf("%w: op_id", ErrMarker)
	}
	m := &Marker{PoolUUID: w.PoolUUID, PoolName: w.PoolName, HostID: w.HostID, FSType: w.FSType, FSUUID: w.FSUUID,
		Device: w.Device, Epoch: w.Epoch, EnrolmentID: enr, OpID: op, Step: w.Step, JournalSeq: w.JournalSeq}
	if len(m.OpID) == 0 {
		m.OpID = nil
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// record returns the store's view of m (its epoch and writer).
func (m *Marker) record() *pb.StorageMarker {
	enr := m.EnrolmentID
	if len(enr) == 0 {
		enr = zeroEnrolment
	}
	return &pb.StorageMarker{Epoch: m.Epoch, EnrolmentId: append([]byte(nil), enr...), OpId: append([]byte(nil), m.OpID...),
		Step: uint32(m.Step), JournalSeq: m.JournalSeq}
}

// sameWriter reports whether the marker has the epoch and writer (enrolment,
// operation, step) the store recorded in r.
func (m *Marker) sameWriter(r *pb.StorageMarker) bool {
	if r == nil {
		return false
	}
	enr := m.EnrolmentID
	if len(enr) == 0 {
		enr = zeroEnrolment
	}
	renr := r.GetEnrolmentId()
	if len(renr) == 0 {
		renr = zeroEnrolment
	}
	return m.Epoch == r.GetEpoch() && bytes.Equal(enr, renr) && bytes.Equal(m.OpID, r.GetOpId()) && uint32(m.Step) == r.GetStep()
}

// clonePool returns a deep copy of a pool record (nil for nil).
func clonePool(p *pb.StoragePool) *pb.StoragePool {
	if c, ok := proto.Clone(p).(*pb.StoragePool); ok {
		return c
	}
	return nil
}

// cloneMarker returns a deep copy of a stored marker (nil for nil).
func cloneMarker(m *pb.StorageMarker) *pb.StorageMarker {
	if m == nil {
		return nil
	}
	if c, ok := proto.Clone(m).(*pb.StorageMarker); ok {
		return c
	}
	return nil
}
