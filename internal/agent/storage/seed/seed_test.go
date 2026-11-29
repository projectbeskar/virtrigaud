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

package seed

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"flag"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite the golden images")

const (
	testUserData = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys: [\"ssh-ed25519 AAAA test\"]\n"
	testMetaData = "instance-id: i-0123456789abcdef\nlocal-hostname: vm-1234\n"
	testNetwork  = "version: 2\nethernets:\n  eth0:\n    dhcp4: true\n"
)

func fullInput() Input {
	return Input{UserData: []byte(testUserData), MetaData: []byte(testMetaData), NetworkConfig: []byte(testNetwork)}
}

func TestImageReadsBack(t *testing.T) {
	tests := []struct {
		name string
		in   Input
		want map[string]string
	}{
		{"user-data and meta-data", Input{UserData: []byte(testUserData), MetaData: []byte(testMetaData)},
			map[string]string{"user-data": testUserData, "meta-data": testMetaData}},
		{"with network-config", fullInput(),
			map[string]string{"user-data": testUserData, "meta-data": testMetaData, "network-config": testNetwork}},
		{"empty files", Input{}, map[string]string{"user-data": "", "meta-data": ""}},
		{"exactly one sector", Input{UserData: bytes.Repeat([]byte{'a'}, SectorSize), MetaData: []byte("x")},
			map[string]string{"user-data": strings.Repeat("a", SectorSize), "meta-data": "x"}},
		{"one byte over a sector", Input{UserData: bytes.Repeat([]byte{'b'}, SectorSize+1), MetaData: []byte("x")},
			map[string]string{"user-data": strings.Repeat("b", SectorSize+1), "meta-data": "x"}},
		{"binary user-data", Input{UserData: []byte{0, 1, 2, 0xff, 0xfe, 0}, MetaData: []byte("i")},
			map[string]string{"user-data": "\x00\x01\x02\xff\xfe\x00", "meta-data": "i"}},
		{"largest", Input{UserData: bytes.Repeat([]byte{'u'}, MaxUserData), MetaData: bytes.Repeat([]byte{'m'}, MaxMetaData),
			NetworkConfig: bytes.Repeat([]byte{'n'}, MaxNetworkConfig)},
			map[string]string{"user-data": strings.Repeat("u", MaxUserData), "meta-data": strings.Repeat("m", MaxMetaData),
				"network-config": strings.Repeat("n", MaxNetworkConfig)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img, err := Bytes(tt.in)
			require.NoError(t, err)
			size, err := Size(tt.in)
			require.NoError(t, err)
			assert.EqualValues(t, len(img), size)
			assert.Zero(t, len(img)%SectorSize)
			assert.LessOrEqual(t, len(img), MaxImageSize)

			iso, err := readISO(img)
			require.NoError(t, err)
			assert.Equal(t, VolumeID, iso.volumeID)
			assert.Equal(t, VolumeID, iso.jolietVolume)
			assert.True(t, iso.hasRockRidge)
			assert.Equal(t, [2][2]uint32{{secRoot, secRoot}, {secJolietRoot, secJolietRoot}}, iso.pathTableRoot)
			assert.Len(t, iso.primary, len(tt.want))
			for name, want := range tt.want {
				assert.Equal(t, want, string(iso.primary[name]), "Rock Ridge %s", name)
				assert.Equal(t, want, string(iso.joliet[name]), "Joliet %s", name)
			}
			assert.Equal(t, names(iso.primary), names(iso.joliet))
			assert.Len(t, iso.primaryPlain, len(tt.want))
		})
	}
}

// The worst-case image stays below the whole-image cap.
func TestWorstCaseUnderImageCap(t *testing.T) {
	size, err := Size(Input{UserData: make([]byte, MaxUserData), MetaData: make([]byte, MaxMetaData), NetworkConfig: make([]byte, MaxNetworkConfig)})
	require.NoError(t, err)
	assert.Less(t, size, int64(MaxImageSize))
}

// The same input gives the same bytes, however it is written, and Write does
// not modify its input.
func TestDeterministicAndStreaming(t *testing.T) {
	in := fullInput()
	a, err := Bytes(in)
	require.NoError(t, err)
	b, err := Bytes(fullInput())
	require.NoError(t, err)
	assert.Equal(t, sha256.Sum256(a), sha256.Sum256(b))
	assert.Equal(t, fullInput(), in, "the input is unchanged")

	var buf bytes.Buffer
	n, err := Write(&buf, in)
	require.NoError(t, err)
	assert.EqualValues(t, len(a), n)
	assert.Equal(t, a, buf.Bytes())
}

// Golden images: byte-exact output for fixed inputs. Run with -update to
// rewrite them after an intended format change.
func TestGoldenImages(t *testing.T) {
	for name, in := range map[string]Input{
		"minimal": {UserData: []byte(testUserData), MetaData: []byte(testMetaData)},
		"network": fullInput(),
	} {
		img, err := Bytes(in)
		require.NoError(t, err)
		path := filepath.Join("testdata", name+".iso")
		if *update {
			require.NoError(t, os.MkdirAll("testdata", 0o755))
			require.NoError(t, os.WriteFile(path, img, 0o644))
		}
		want, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, img), "%s differs from its golden image", name)
		_, err = readISO(want)
		assert.NoError(t, err, "the golden image reads back")
	}
}

// Inputs above a cap are refused with sizes only, before anything is written
// (guards seed-cap-user-data, seed-cap-meta-data, seed-cap-network-config).
func TestCapsRefused(t *testing.T) {
	secret := bytes.Repeat([]byte("hunter2"), MaxUserData/7+1)
	tests := []struct {
		name string
		in   Input
	}{
		{"user-data", Input{UserData: secret}},
		{"meta-data", Input{MetaData: make([]byte, MaxMetaData+1)}},
		{"network-config", Input{NetworkConfig: make([]byte, MaxNetworkConfig+1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			n, err := Write(&buf, tt.in)
			require.ErrorIs(t, err, ErrInput)
			assert.Zero(t, n)
			assert.Zero(t, buf.Len(), "nothing written")
			assert.Contains(t, err.Error(), tt.name)
			assert.NotContains(t, err.Error(), "hunter2", "no content in the error")
			_, err = Size(tt.in)
			assert.ErrorIs(t, err, ErrInput)
			_, err = Bytes(tt.in)
			assert.ErrorIs(t, err, ErrInput)
		})
	}
	_, err := Bytes(Input{UserData: make([]byte, MaxUserData)})
	assert.NoError(t, err, "exactly the cap")
}

type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("disk full")
	}
	if len(p) > f.n {
		k := f.n
		f.n = 0
		return k, errors.New("disk full")
	}
	f.n -= len(p)
	return len(p), nil
}

// A failing writer's error is reported, wrapped.
func TestWriterErrors(t *testing.T) {
	total, err := Size(fullInput())
	require.NoError(t, err)
	for _, at := range []int{0, 100, secData * SectorSize, secData*SectorSize + 10, int(total) - 1} {
		n, err := Write(&failAfter{n: at}, fullInput())
		require.Error(t, err, "fail at %d", at)
		assert.Contains(t, err.Error(), "disk full")
		assert.LessOrEqual(t, n, int64(at))
	}
}

// The fixed part of the image is what the layout table says.
func TestLayout(t *testing.T) {
	img, err := Bytes(Input{UserData: []byte("u"), MetaData: []byte("m")})
	require.NoError(t, err)
	assert.Len(t, img, (secData+2)*SectorSize)
	assert.Equal(t, []byte("\x01CD001\x01"), img[secPVD*SectorSize:secPVD*SectorSize+7])
	assert.Equal(t, []byte("\x02CD001\x01"), img[secSVD*SectorSize:secSVD*SectorSize+7])
	assert.Equal(t, []byte("\xffCD001\x01"), img[secTerminator*SectorSize:secTerminator*SectorSize+7])
	assert.Equal(t, "m", string(img[secData*SectorSize:secData*SectorSize+1]), "meta-data first")
	assert.Equal(t, "u", string(img[(secData+1)*SectorSize:(secData+1)*SectorSize+1]))
}

// If xorriso or isoinfo are installed, they read the image back the same.
func TestCrossCheckWithTools(t *testing.T) {
	img, err := Bytes(fullInput())
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "seed.iso")
	require.NoError(t, os.WriteFile(path, img, 0o600))

	ran := false
	if isoinfo, err := exec.LookPath("isoinfo"); err == nil {
		ran = true
		run := func(args ...string) string {
			out, err := exec.Command(isoinfo, append(args, "-i", path)...).CombinedOutput()
			require.NoError(t, err, "isoinfo %v: %s", args, out)
			return string(out)
		}
		d := run("-d")
		assert.Contains(t, d, "Volume id: cidata")
		assert.Contains(t, d, "Joliet with UCS level 3 found")
		assert.Contains(t, d, "Rock Ridge signatures version 1 found")
		for _, flagName := range []string{"-J", "-R"} {
			l := run(flagName, "-l")
			for _, n := range []string{"user-data", "meta-data", "network-config"} {
				assert.Contains(t, l, n, "isoinfo %s -l", flagName)
			}
		}
		for flagName, files := range map[string]map[string]string{
			"-J": {"/user-data": testUserData, "/meta-data": testMetaData, "/network-config": testNetwork},
			"-R": {"/user-data": testUserData, "/meta-data": testMetaData, "/network-config": testNetwork},
		} {
			for f, want := range files {
				assert.Equal(t, want, run(flagName, "-x", f), "isoinfo %s -x %s", flagName, f)
			}
		}
	}
	if xorriso, err := exec.LookPath("xorriso"); err == nil {
		ran = true
		out, err := exec.Command(xorriso, "-abort_on", "FAILURE", "-indev", path, "-pvd_info", "-find", "/", "-exec", "report_lba").CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "Volume Id    : cidata")
		for _, n := range []string{"user-data", "meta-data", "network-config"} {
			assert.Contains(t, string(out), n)
		}
		dst := filepath.Join(t.TempDir(), "out")
		t.Cleanup(func() { // extracted trees are read-only
			_ = filepath.WalkDir(dst, func(p string, _ fs.DirEntry, err error) error {
				if err == nil {
					_ = os.Chmod(p, 0o700)
				}
				return nil
			})
		})
		out, err = exec.Command(xorriso, "-abort_on", "FAILURE", "-osirrox", "on", "-indev", path, "-extract", "/", dst).CombinedOutput()
		require.NoError(t, err, string(out))
		got, err := os.ReadFile(filepath.Join(dst, "user-data"))
		require.NoError(t, err)
		assert.Equal(t, testUserData, string(got))
	}
	if blkid, err := exec.LookPath("blkid"); err == nil {
		ran = true
		out, err := exec.Command(blkid, "-p", "-o", "export", path).CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "LABEL=cidata")
		assert.Contains(t, string(out), "TYPE=iso9660")
	}
	if !ran {
		t.Skip("none of isoinfo, xorriso and blkid is installed")
	}
}

// Fuzz: any input within the caps writes an image that reads back unchanged
// in both trees, is deterministic and has the size Size reports; any input
// above a cap is refused without panicking.
func FuzzWrite(f *testing.F) {
	f.Add([]byte(testUserData), []byte(testMetaData), []byte(testNetwork))
	f.Add([]byte{}, []byte{}, []byte{})
	f.Add(bytes.Repeat([]byte{0}, SectorSize), []byte("x"), []byte(nil))
	f.Add(bytes.Repeat([]byte{0xff}, SectorSize+1), []byte{}, bytes.Repeat([]byte{'n'}, SectorSize-1))
	f.Fuzz(func(t *testing.T, u, m, n []byte) {
		in := Input{UserData: u, MetaData: m, NetworkConfig: n}
		img, err := Bytes(in)
		if err != nil {
			if !errors.Is(err, ErrInput) {
				t.Fatalf("unexpected error: %v", err)
			}
			return
		}
		size, err := Size(in)
		if err != nil || int64(len(img)) != size {
			t.Fatalf("size %d, image %d (%v)", size, len(img), err)
		}
		iso, err := readISO(img)
		if err != nil {
			t.Fatalf("image does not read back: %v", err)
		}
		want := map[string][]byte{UserDataName: u, MetaDataName: m}
		if len(n) > 0 {
			want[NetworkConfigName] = n
		}
		for _, tree := range []map[string][]byte{iso.primary, iso.joliet} {
			if len(tree) != len(want) {
				t.Fatalf("%d files, want %d", len(tree), len(want))
			}
			for k, v := range want {
				if !bytes.Equal(tree[k], v) {
					t.Fatalf("%s differs", k)
				}
			}
		}
		again, err := Bytes(in)
		if err != nil || !bytes.Equal(img, again) {
			t.Fatal("not deterministic")
		}
	})
}

// FuzzReadISO: the test reader (the oracle of FuzzWrite) never panics on
// hostile bytes.
func FuzzReadISO(f *testing.F) {
	img, err := Bytes(fullInput())
	require.NoError(f, err)
	f.Add(img)
	f.Add(img[:secData*SectorSize])
	f.Add(img[:len(img)-SectorSize])
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, in []byte) {
		_, _ = readISO(in)
	})
}

// An empty file still gets a sector of its own, so that its extent never
// points past the image or shares a sector with another file.
func TestEmptyFileHasOwnSector(t *testing.T) {
	img, err := Bytes(Input{})
	require.NoError(t, err)
	assert.Len(t, img, (secData+2)*SectorSize, "meta-data and user-data take one sector each")
	es, total, err := plan(Input{})
	require.NoError(t, err)
	require.Len(t, es, 2)
	assert.EqualValues(t, secData, es[0].lba)
	assert.EqualValues(t, secData+1, es[1].lba)
	assert.EqualValues(t, secData+2, total)
	assert.EqualValues(t, 1, es[0].secs)
}
