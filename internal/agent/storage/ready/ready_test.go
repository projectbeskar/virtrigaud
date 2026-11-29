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

package ready

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPool    = "0123456789abcdef0123456789abcdef"
	testBinding = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testOp      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testCreate  = "cccccccccccccccccccccccccccccccc"
	testVM      = "vm-1234"
	testStamp   = testBinding + "/" + testCreate
	testSeedSum = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	testDigest  = "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func sampleReady() *Ready {
	return &Ready{
		PoolUUID: testPool, VM: testVM, Binding: testBinding, VMUnixUID: 70001, Gen: 3, OpID: testOp, CreateOp: testCreate,
		Clone: CloneReflink, Image: Image{Digest: testDigest, Format: FormatRaw},
		Files: []File{
			{Name: RootName, Role: RoleRoot, Ino: 101, BtimeNS: 1_700_000_000_123_456_789, Stamp: testStamp, SizeMin: 10 << 30},
			{Name: "data-logs.raw", Role: RoleData, Ino: 102, BtimeNS: 1_700_000_000_223_456_789, Stamp: testStamp, SizeMin: 1 << 30},
			{Name: SeedName, Role: RoleSeed, Ino: 103, BtimeNS: 1_700_000_000_323_456_789, Stamp: testStamp, Size: 374784, SHA256: testSeedSum},
		},
	}
}

func sampleObserved(r *Ready) []Observed {
	var obs []Observed
	for _, f := range r.Files {
		o := Observed{Name: f.Name, Ino: f.Ino, BtimeNS: f.BtimeNS, HasBtime: true, Stamp: f.Stamp, Size: f.SizeMin}
		if f.Role == RoleSeed {
			o.Size, o.SHA256 = f.Size, f.SHA256
		}
		obs = append(obs, o)
	}
	return obs
}

func sampleExpect() Expect {
	return Expect{PoolUUID: testPool, VM: testVM, Binding: testBinding, RecordGen: 3, Boot: true, Files: storeFiles(sampleReady())}
}

func mustEncode(t testing.TB, r *Ready) []byte {
	t.Helper()
	b, err := Encode(r)
	require.NoError(t, err)
	return b
}

// The encoding is canonical: golden bytes, decimal-string integers, sorted
// files, deterministic, and a round trip returns the record.
func TestEncodeGoldenAndRoundTrip(t *testing.T) {
	b := mustEncode(t, sampleReady())
	want := `{"v":2,"pool_uuid":"` + testPool + `","vm":"vm-1234","binding":"` + testBinding + `","vm_unix_uid":"70001","gen":"3",` +
		`"op_id":"` + testOp + `","create_op":"` + testCreate + `","clone":"reflink","image":{"digest":"` + testDigest + `","fmt":"raw"},` +
		`"files":[` +
		`{"name":"disk.raw","role":"root","ino":"101","btime_ns":"1700000000123456789","stamp":"` + testStamp + `","size_min":"10737418240"},` +
		`{"name":"data-logs.raw","role":"data","ino":"102","btime_ns":"1700000000223456789","stamp":"` + testStamp + `","size_min":"1073741824"},` +
		`{"name":"seed.iso","role":"seed","ino":"103","btime_ns":"1700000000323456789","stamp":"` + testStamp + `","size":"374784","sha256":"` + testSeedSum + `"}],`
	require.True(t, strings.HasPrefix(string(b), want), string(b))
	assert.Regexp(t, `,"crc":"[0-9a-f]{8}"\}$`, string(b))

	got, err := Decode(b)
	require.NoError(t, err)
	assert.Equal(t, sampleReady(), got)

	shuffled := sampleReady()
	shuffled.Files[0], shuffled.Files[2] = shuffled.Files[2], shuffled.Files[0]
	assert.Equal(t, b, mustEncode(t, shuffled), "file order in the input does not change the encoding")
	assert.Equal(t, b, mustEncode(t, got), "deterministic")
}

// Integers above 2^53 survive as exact decimal strings.
func TestLargeIntegersAreExact(t *testing.T) {
	r := sampleReady()
	r.Files[0].Ino = 1<<64 - 1
	r.Files[0].BtimeNS = 1<<63 - 1
	r.Files[0].SizeMin = 1<<63 + 12345
	got, err := Decode(mustEncode(t, r))
	require.NoError(t, err)
	assert.Equal(t, r.Files[0], got.Files[0])
}

// A record without a root disk and one seed, or with too many data disks, is
// refused (guards ready-roles, ready-max-data).
func TestFileSetRules(t *testing.T) {
	r := sampleReady()
	r.Files = r.Files[:2]
	_, err := Encode(r)
	require.ErrorIs(t, err, ErrReady, "no seed")

	r = sampleReady()
	r.Files = append(r.Files, File{Name: SeedName, Role: RoleSeed, Ino: 9, BtimeNS: 9, Stamp: testStamp, Size: 1, SHA256: testSeedSum})
	_, err = Encode(r)
	require.ErrorIs(t, err, ErrReady, "two seeds")

	r = sampleReady()
	r.Files = r.Files[1:]
	_, err = Encode(r)
	require.ErrorIs(t, err, ErrReady, "no root")

	r = sampleReady()
	for i := 0; i < MaxDataDisks; i++ {
		r.Files = append(r.Files, File{Name: dataFileName("d" + strings.Repeat("x", i%5) + string(rune('a'+i/5)) + string(rune('a'+i%5))),
			Role: RoleData, Ino: uint64(200 + i), BtimeNS: 5, Stamp: testStamp, SizeMin: 1})
	}
	_, err = Encode(r)
	require.ErrorIs(t, err, ErrReady, "%d data disks", MaxDataDisks+1)
	r.Files = r.Files[:len(r.Files)-1]
	_, err = Encode(r)
	require.NoError(t, err, "exactly the maximum")
}

// A file's stamp must name the record's binding (guard ready-stamp-binding)
// and be well formed.
func TestStampRules(t *testing.T) {
	other := strings.Repeat("f", 32) + "/" + testCreate
	for name, stamp := range map[string]string{
		"another binding": other, "no slash": testBinding, "short op": testBinding + "/abc",
		"empty": "", "two slashes": testStamp + "/" + testCreate,
	} {
		r := sampleReady()
		r.Files[0].Stamp = stamp
		_, err := Encode(r)
		assert.ErrorIs(t, err, ErrReady, name)
	}
}

// Field rules.
func TestFieldRules(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Ready)
	}{
		{"pool", func(r *Ready) { r.PoolUUID = "X" }},
		{"pool upper case", func(r *Ready) { r.PoolUUID = strings.ToUpper(testPool) }},
		{"vm empty", func(r *Ready) { r.VM = "" }},
		{"vm slash", func(r *Ready) { r.VM = "a/b" }},
		{"vm dots", func(r *Ready) { r.VM = ".." }},
		{"binding", func(r *Ready) { r.Binding = "abc" }},
		{"uid zero", func(r *Ready) { r.VMUnixUID = 0 }},
		{"gen zero", func(r *Ready) { r.Gen = 0 }},
		{"op", func(r *Ready) { r.OpID = "" }},
		{"create op", func(r *Ready) { r.CreateOp = testCreate + "0" }},
		{"clone", func(r *Ready) { r.Clone = "link" }},
		{"digest scheme", func(r *Ready) { r.Image.Digest = "md5:" + strings.Repeat("a", 64) }},
		{"digest length", func(r *Ready) { r.Image.Digest = "sha256:abc" }},
		{"image format", func(r *Ready) { r.Image.Format = "vmdk" }},
		{"role", func(r *Ready) { r.Files[0].Role = "boot" }},
		{"root name", func(r *Ready) { r.Files[0].Name = "disk0.raw" }},
		{"data name", func(r *Ready) { r.Files[1].Name = "data-.raw" }},
		{"data name traversal", func(r *Ready) { r.Files[1].Name = "data-../x.raw" }},
		{"data upper case", func(r *Ready) { r.Files[1].Name = "data-A.raw" }},
		{"data duplicate", func(r *Ready) { r.Files = append(r.Files, r.Files[1]) }},
		{"ino zero", func(r *Ready) { r.Files[0].Ino = 0 }},
		{"btime zero", func(r *Ready) { r.Files[0].BtimeNS = 0 }},
		{"btime negative", func(r *Ready) { r.Files[0].BtimeNS = -5 }},
		{"size_min zero", func(r *Ready) { r.Files[0].SizeMin = 0 }},
		{"root with size", func(r *Ready) { r.Files[0].Size = 5 }},
		{"root with hash", func(r *Ready) { r.Files[0].SHA256 = testSeedSum }},
		{"seed size zero", func(r *Ready) { r.Files[2].Size = 0 }},
		{"seed size_min", func(r *Ready) { r.Files[2].SizeMin = 1 }},
		{"seed hash", func(r *Ready) { r.Files[2].SHA256 = "abc" }},
		{"seed name", func(r *Ready) { r.Files[2].Name = "seed2.iso" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := sampleReady()
			tt.edit(r)
			_, err := Encode(r)
			assert.ErrorIs(t, err, ErrReady)
		})
	}
	_, err := Encode(nil)
	assert.ErrorIs(t, err, ErrReady)
}

// A record whose seal or canonical form does not verify is refused (guards
// ready-crc and ready-canonical), and so is anything else that is not exactly
// what Encode writes.
func TestDecodeRefusesCorruption(t *testing.T) {
	good := mustEncode(t, sampleReady())
	replace := func(old, new string) []byte { return bytes.Replace(good, []byte(old), []byte(new), 1) }

	t.Run("changed field breaks the seal", func(t *testing.T) {
		_, err := Decode(replace(`"gen":"3"`, `"gen":"4"`))
		require.ErrorIs(t, err, ErrReady)
		assert.Contains(t, err.Error(), "seal")
	})
	t.Run("wrong crc", func(t *testing.T) {
		b := append([]byte(nil), good...)
		b[len(b)-3] ^= 1 // flip a hex digit of the crc
		_, err := Decode(b)
		require.ErrorIs(t, err, ErrReady)
		assert.Contains(t, err.Error(), "seal")
	})
	t.Run("non-canonical spellings with a valid seal", func(t *testing.T) {
		// Each variant keeps a CRC that is correct for the canonical content,
		// so only the canonical-form check can refuse it.
		for name, b := range map[string][]byte{
			"white space":      replace(`"v":2,`, `"v": 2,`),
			"leading zero":     replace(`"gen":"3"`, `"gen":"03"`),
			"escaped letter":   replace(`"vm-1234"`, "\"vm\\"+"u002d1234\""),
			"duplicate member": replace(`"v":2,`, `"v":2,"v":2,`),
			"upper-case key":   replace(`"gen":`, `"Gen":`),
			"crc upper case":   bytes.ToUpper(good[len(good)-12:]),
		} {
			if name == "crc upper case" {
				b = append(append([]byte(nil), good[:len(good)-12]...), b...)
			}
			_, err := Decode(b)
			assert.ErrorIs(t, err, ErrReady, name)
		}
	})
	t.Run("trailing data and other garbage", func(t *testing.T) {
		for name, b := range map[string][]byte{
			"nil":            nil,
			"empty object":   []byte("{}"),
			"newline":        append(append([]byte(nil), good...), '\n'),
			"second record":  append(append([]byte(nil), good...), good...),
			"unknown member": replace(`{"v":2,`, `{"v":2,"x":1,`),
			"not json":       []byte("READY"),
			"array":          []byte("[]"),
			"too big":        bytes.Repeat([]byte{' '}, MaxSize+1),
			"truncated":      good[:len(good)/2],
			"gen as number":  replace(`"gen":"3"`, `"gen":3`),
		} {
			_, err := Decode(b)
			assert.ErrorIs(t, err, ErrReady, name)
		}
	})
}

// A version other than 2 is refused, whatever its seal (guard ready-version).
func TestDecodeRefusesOtherVersions(t *testing.T) {
	for _, v := range []int{0, 1, 3, 99, -1} {
		b, err := encode(sampleReady(), v)
		require.NoError(t, err)
		_, err = Decode(b)
		require.ErrorIs(t, err, ErrVersion, "version %d", v)
		assert.ErrorIs(t, err, ErrReady)
	}
	_, err := Decode([]byte(`{"v":"2"}`))
	assert.ErrorIs(t, err, ErrReady)
}

func TestVerifyAccepts(t *testing.T) {
	r := sampleReady()
	v := Verify(mustEncode(t, r), sampleExpect(), sampleObserved(r))
	assert.Equal(t, Verdict{Verified: true}, v)

	// Larger disks pass (size_min is a lower bound: a crash between
	// ftruncate and the READY rewrite still verifies).
	obs := sampleObserved(r)
	obs[0].Size += 1 << 30
	assert.True(t, Verify(mustEncode(t, r), sampleExpect(), obs).Verified)

	// The seed's hash is only read at boot.
	obs = sampleObserved(r)
	obs[2].SHA256 = ""
	exp := sampleExpect()
	exp.Boot = false
	assert.True(t, Verify(mustEncode(t, r), exp, obs).Verified)
}

// Every rule of verification holds a binding, with its reason (one case per
// guard ready-match-*, ready-gen-*, ready-btime-mask, ready-file-*,
// ready-size-min, ready-seed-*).
func TestVerifyHolds(t *testing.T) {
	tests := []struct {
		name   string
		expect func(*Expect)
		obs    func([]Observed) []Observed
		reason Reason
		detail string
	}{
		{"other pool", func(e *Expect) { e.PoolUUID = strings.Repeat("1", 32) }, nil, ReasonForeign, "pool_uuid"},
		{"other vm", func(e *Expect) { e.VM = "vm-other" }, nil, ReasonForeign, "vm"},
		{"other binding", func(e *Expect) { e.Binding = strings.Repeat("1", 32) }, nil, ReasonForeign, "binding"},
		{"record behind the file", func(e *Expect) { e.RecordGen = 2 }, nil, ReasonJournalBehind, "gen"},
		{"file behind the record", func(e *Expect) { e.RecordGen = 4 }, nil, ReasonPoolBehind, "gen"},
		{"no birth time", nil, func(o []Observed) []Observed { o[1].HasBtime = false; return o }, ReasonUnverifiable, "no birth time"},
		{"missing file", nil, func(o []Observed) []Observed { return o[:2] }, ReasonFileSet, "not observed"},
		{"extra file", nil, func(o []Observed) []Observed { return append(o, Observed{Name: "evil.raw", HasBtime: true}) }, ReasonFileSet, "unexpected"},
		{"duplicate observation", nil, func(o []Observed) []Observed { return append(o, o[0]) }, ReasonFileSet, "twice"},
		{"inode", nil, func(o []Observed) []Observed { o[0].Ino++; return o }, ReasonFileIdentity, "inode"},
		{"btime", nil, func(o []Observed) []Observed { o[1].BtimeNS++; return o }, ReasonFileIdentity, "birth time"},
		{"stamp", nil, func(o []Observed) []Observed { o[2].Stamp = strings.Repeat("f", 32) + "/" + testCreate; return o }, ReasonFileIdentity, "stamp"},
		{"disk too small", nil, func(o []Observed) []Observed { o[0].Size--; return o }, ReasonFileSize, "size_min"},
		{"data disk too small", nil, func(o []Observed) []Observed { o[1].Size = 0; return o }, ReasonFileSize, "size_min"},
		{"seed larger", nil, func(o []Observed) []Observed { o[2].Size++; return o }, ReasonFileSize, "size"},
		{"seed smaller", nil, func(o []Observed) []Observed { o[2].Size--; return o }, ReasonFileSize, "size"},
		{"seed hash", nil, func(o []Observed) []Observed { o[2].SHA256 = strings.Repeat("0", 64); return o }, ReasonSeedHash, "sha256"},
		{"seed hash not read at boot", nil, func(o []Observed) []Observed { o[2].SHA256 = ""; return o }, ReasonSeedHash, "sha256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := sampleReady()
			exp, obs := sampleExpect(), sampleObserved(r)
			if tt.expect != nil {
				tt.expect(&exp)
			}
			if tt.obs != nil {
				obs = tt.obs(obs)
			}
			v := Verify(mustEncode(t, r), exp, obs)
			assert.False(t, v.Verified)
			assert.Equal(t, tt.reason, v.Reason)
			assert.Contains(t, v.Detail, tt.detail)
		})
	}
}

// A record that does not decode is unverifiable (a hold), never absent and
// never a panic.
func TestVerifyUnverifiable(t *testing.T) {
	r := sampleReady()
	good := mustEncode(t, r)
	v3, err := encode(r, 3)
	require.NoError(t, err)
	for name, b := range map[string][]byte{
		"nil": nil, "truncated": good[:len(good)-9], "bit flip": bytes.Replace(good, []byte(`"ino":"101"`), []byte(`"ino":"102"`), 1),
		"future version": v3, "garbage": []byte("\x00\xff{"),
	} {
		v := Verify(b, sampleExpect(), sampleObserved(r))
		assert.False(t, v.Verified, name)
		assert.Equal(t, ReasonUnverifiable, v.Reason, name)
	}
}

// Neither an error nor a verdict quotes the record's content.
func TestNoContentInErrors(t *testing.T) {
	good := mustEncode(t, sampleReady())
	_, err := Decode(bytes.Replace(good, []byte(testPool), []byte("zz"), 1))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testPool)
	assert.NotContains(t, err.Error(), testVM)
}

// sealUnchecked seals r with its files in the given order and without any
// field validation, as a damaged or hostile writer could.
func sealUnchecked(t testing.TB, r *Ready, order ...int) []byte {
	t.Helper()
	w := r.wire(Version)
	files := make([]fileWire, 0, len(order))
	for _, i := range order {
		files = append(files, w.Files[i])
	}
	w.Files = files
	body, err := canonicalBody(w)
	require.NoError(t, err)
	return withCRC(body, crcOf(body))
}

// A record whose files are not in canonical order is refused even with a
// valid seal and a spelling that is its own re-encoding (guard
// ready-file-order); Verify holds it as unverifiable.
func TestDecodeRefusesPermutedFiles(t *testing.T) {
	r := sampleReady() // root, data, seed
	_, err := Decode(sealUnchecked(t, r, 0, 1, 2))
	require.NoError(t, err, "the unchecked sealer writes the canonical order too")
	for _, order := range [][]int{{2, 1, 0}, {1, 0, 2}, {0, 2, 1}, {2, 0, 1}, {1, 2, 0}} {
		b := sealUnchecked(t, r, order...)
		_, err := Decode(b)
		require.ErrorIs(t, err, ErrReady, "order %v", order)
		v := Verify(b, sampleExpect(), sampleObserved(r))
		assert.Equal(t, ReasonUnverifiable, v.Reason, "order %v", order)
	}
}

// A sealed negative birth time is refused: the record has no sign.
func TestDecodeRefusesNegativeBtime(t *testing.T) {
	r := sampleReady()
	r.Files[0].BtimeNS = -5
	_, err := Decode(sealUnchecked(t, r, 0, 1, 2))
	assert.ErrorIs(t, err, ErrReady)
}

// A record of MaxSize+1 bytes is refused before it is parsed.
func TestDecodeRefusesOversize(t *testing.T) {
	good := mustEncode(t, sampleReady())
	big := append(append([]byte(nil), good...), bytes.Repeat([]byte{' '}, MaxSize+1-len(good))...)
	require.Len(t, big, MaxSize+1)
	_, err := Decode(big)
	require.ErrorIs(t, err, ErrReady)
	assert.Contains(t, err.Error(), "bytes")
}

// Check validates the record it is given: a nil one or one without files is
// unverifiable (guard ready-check-validates).
func TestCheckValidatesRecord(t *testing.T) {
	assert.Equal(t, ReasonUnverifiable, Check(nil, sampleExpect(), nil).Reason)
	empty := &Ready{PoolUUID: testPool, VM: testVM, Binding: testBinding, Gen: 3}
	v := Check(empty, sampleExpect(), nil)
	assert.False(t, v.Verified)
	assert.Equal(t, ReasonUnverifiable, v.Reason)

	r := sampleReady()
	r.Files[0], r.Files[2] = r.Files[2], r.Files[0]
	v = Check(r, sampleExpect(), sampleObserved(r))
	assert.Equal(t, ReasonUnverifiable, v.Reason, "files out of order")
}

func storeFiles(r *Ready) []StoreFile {
	var out []StoreFile
	for _, f := range r.Files {
		out = append(out, StoreFile{Name: f.Name, Ino: f.Ino, BtimeNS: f.BtimeNS, Stamp: f.Stamp, SHA256: f.SHA256})
	}
	return out
}

// The record must equal the store's identities, which are always supplied
// (guard ready-store-match).
func TestVerifyAgainstStore(t *testing.T) {
	r := sampleReady()
	raw := mustEncode(t, r)
	exp := sampleExpect()
	exp.Files = storeFiles(r)
	assert.True(t, Verify(raw, exp, sampleObserved(r)).Verified)

	tests := []struct {
		name string
		edit func([]StoreFile) []StoreFile
	}{
		{"inode", func(f []StoreFile) []StoreFile { f[0].Ino++; return f }},
		{"birth time", func(f []StoreFile) []StoreFile { f[1].BtimeNS++; return f }},
		{"stamp", func(f []StoreFile) []StoreFile { f[2].Stamp = strings.Repeat("f", 32) + "/" + testCreate; return f }},
		{"seed hash", func(f []StoreFile) []StoreFile { f[2].SHA256 = strings.Repeat("0", 64); return f }},
		{"missing file", func(f []StoreFile) []StoreFile { return f[:2] }},
		{"extra file", func(f []StoreFile) []StoreFile { return append(f, StoreFile{Name: "x.raw"}) }},
		{"renamed file", func(f []StoreFile) []StoreFile { f[1].Name = "data-other.raw"; return f }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := sampleExpect()
			e.Files = tt.edit(storeFiles(r))
			v := Verify(raw, e, sampleObserved(r))
			assert.False(t, v.Verified)
			assert.Equal(t, ReasonStoreMismatch, v.Reason)
		})
	}

	// The store's files are required, and so is its seed hash.
	e := sampleExpect()
	e.Files = nil
	assert.Equal(t, ReasonStoreMismatch, Verify(raw, e, sampleObserved(r)).Reason, "no store files")
	e = sampleExpect()
	e.Files[2].SHA256 = ""
	assert.Equal(t, ReasonStoreMismatch, Verify(raw, e, sampleObserved(r)).Reason, "no store seed hash")
}

// A hostile observed name is quoted in the detail, never echoed raw.
func TestDetailQuotesObservedNames(t *testing.T) {
	r := sampleReady()
	obs := sampleObserved(r)
	obs = append(obs, Observed{Name: "x\nFAKE LOG LINE", HasBtime: true}, Observed{Name: "x\nFAKE LOG LINE", HasBtime: true})
	v := Verify(mustEncode(t, r), sampleExpect(), obs)
	require.Equal(t, ReasonFileSet, v.Reason)
	assert.NotContains(t, v.Detail, "\n")
	assert.Contains(t, v.Detail, `\n`)
}
