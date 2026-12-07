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

package inventory

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/server"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// TestDevCatalogEntries: a development build's catalog adds the host helper,
// the launcher and the static qemu-img, none required, at the paths the
// launcher's profiles, the helper and the units use.
func TestDevCatalogEntries(t *testing.T) {
	want := map[string]string{"virtrigaud-helper": HelperPath, "virtrigaud-launcher": LauncherPath, "qemu-img": QemuImgPath}
	found := 0
	for _, e := range DefaultCatalog() {
		path, ok := want[e.Name]
		if !ok {
			continue
		}
		found++
		if e.Required || len(e.Files) != 1 || e.Files[0].Path != path || e.Files[0].Optional {
			t.Errorf("%s: %+v", e.Name, e)
		}
	}
	if found != len(want) {
		t.Fatalf("%d of %d development components in the catalog", found, len(want))
	}
	if err := validateCatalog(DefaultCatalog()); err != nil {
		t.Fatal(err)
	}
	if QemuImgPath != profile.QemuImgPath || QemuImgVersion != profile.QemuImgVersion {
		t.Errorf("qemu-img: catalog %s, profiles %s", QemuImgPath, profile.QemuImgPath)
	}
	if LauncherPath != server.LauncherPath {
		t.Errorf("launcher: catalog %s, helper %s", LauncherPath, server.LauncherPath)
	}
	unit, err := os.ReadFile(filepath.Join("..", "..", "..", "packaging", "systemd", "vrtg-helper-vmm.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart="+HelperPath+" ") {
		t.Errorf("the vmm helper unit does not start %s", HelperPath)
	}
}

// TestQemuImgManifestParses: the manifest the artefact build writes is a
// valid host-components manifest of the qemu-img component, with the file
// digest the catalog knows.
func TestQemuImgManifestParses(t *testing.T) {
	cat := map[string]*CatalogEntry{}
	for _, e := range DefaultCatalog() {
		cat[e.Name] = &e
	}
	sum := sha256.Sum256([]byte("qemu-img"))
	m := artefact.NewManifest("qemu-img", profile.QemuImgVersion, "qemu-img-"+profile.QemuImgVersion+"-x86_64-static", "qemu-img", sum)
	b, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	p := parseManifest(b, cat)
	if p.reason != "" || p.component != "qemu-img" || p.decl.version != profile.QemuImgVersion || p.decl.source != artefact.Source {
		t.Fatalf("parsed %+v", p)
	}
	if got := p.decl.fileDigests["qemu-img"]; string(got) != string(sum[:]) {
		t.Fatalf("file digest %x", got)
	}
}
