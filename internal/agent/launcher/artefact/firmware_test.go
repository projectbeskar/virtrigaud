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

package artefact

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// TestCheckFirmware: a firmware passes as a regular file, mode 0644, with
// the manifest's digest; another mode, another digest, a symlink or a
// directory are refused.
func TestCheckFirmware(t *testing.T) {
	data := []byte("firmware image\n")
	good := writeArtefact(t, data, FirmwareMode)
	m := NewManifest("CLOUDHV.fd", "x", "fw", "CLOUDHV.fd", sha256.Sum256(data))
	if err := CheckFirmware(good, m, "CLOUDHV.fd"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o664, 0o600, 0o755, 0o711} {
		if err := CheckFirmware(writeArtefact(t, data, mode), m, "CLOUDHV.fd"); !errors.Is(err, ErrMode) {
			t.Errorf("mode %v: %v", mode, err)
		}
	}
	other := writeArtefact(t, append(data, 'x'), FirmwareMode)
	if err := CheckFirmware(other, m, "CLOUDHV.fd"); !errors.Is(err, ErrDigest) {
		t.Errorf("digest: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckFirmware(link, m, "CLOUDHV.fd"); err == nil {
		t.Error("a symlink was followed")
	}
	if err := CheckFirmware(t.TempDir(), m, "CLOUDHV.fd"); err == nil {
		t.Error("a directory passed")
	}
}

// TestCheckPin: only the pinned release's bytes pass.
func TestCheckPin(t *testing.T) {
	data := []byte("release\n")
	sum := sha256.Sum256(data)
	p := writeArtefact(t, data, WorkloadMode)
	if err := CheckPin(p, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if err := CheckPin(p, profile.CloudHypervisorReleaseSHA256); !errors.Is(err, ErrPin) {
		t.Errorf("another pin: %v", err)
	}
}

// TestCloudHypervisorScript: the install script installs the release the
// profile names, at the modes the launcher verifies, and never fetches.
func TestCloudHypervisorScript(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "hack", "cloud-hypervisor-static.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if m := regexp.MustCompile(`(?m)^CH_VERSION="([^"]+)"$`).FindStringSubmatch(s); m == nil || m[1] != profile.CloudHypervisorVersion {
		t.Fatalf("the script installs %v, the profile runs %s", m, profile.CloudHypervisorVersion)
	}
	if m := regexp.MustCompile(`(?m)^FIRMWARE_TAG="([^"]+)"$`).FindStringSubmatch(s); m == nil || m[1] != profile.CloudHypervisorFirmwareVersion {
		t.Fatalf("the script installs firmware %v, the profile boots %s", m, profile.CloudHypervisorFirmwareVersion)
	}
	for _, want := range []string{`install -m 0711 "${src}/cloud-hypervisor-static" "${ARTEFACT}"`, `install -m 0644 "${src}/CLOUDHV.fd" "${FIRMWARE}"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("the script lacks %q", want)
		}
	}
	for _, banned := range []string{"curl ", "wget "} {
		if strings.Contains(s, banned) {
			t.Fatalf("the script fetches (%q)", banned)
		}
	}
	if !strings.HasSuffix(profile.CloudHypervisorPath, "/"+profile.CloudHypervisorVersion+"/cloud-hypervisor") ||
		!strings.HasSuffix(profile.CloudHypervisorFirmwarePath, "/"+profile.CloudHypervisorFirmwareVersion+"/CLOUDHV.fd") {
		t.Fatal("the profile's paths do not carry its versions")
	}
}
