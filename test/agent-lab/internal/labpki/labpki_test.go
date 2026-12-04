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

package labpki_test

import (
	"bytes"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// TestGenerateAndLoad: a generated lab identity loads back; the host
// certificate chains to the host identity issuer; the host key matches it;
// the record names the lab Provider; every file is private.
func TestGenerateAndLoad(t *testing.T) {
	dir := t.TempDir()
	hostURI, err := labpki.Generate(dir, labpki.Options{Host: "host-b"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := hostidentity.HostURI(labpki.DefaultTrustDomain, labpki.HostNamespace, "host-b")
	if err != nil {
		t.Fatal(err)
	}
	if hostURI != want {
		t.Fatalf("host URI %q, want %q", hostURI, want)
	}
	if got, err := labpki.LoadHostURI(dir); err != nil || got != hostURI {
		t.Fatalf("marker %q, %v", got, err)
	}
	rec, err := labpki.LoadRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Host != "host-b" || rec.ProviderUID != labpki.ProviderUID || len(rec.InstallID) != 16 || len(rec.EnrolmentID) != 16 {
		t.Fatalf("record %+v", rec)
	}
	key, err := labpki.LoadHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := labpki.LoadHostCAPool(dir)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := os.ReadFile(filepath.Join(dir, labpki.DirPKI, trust.FileHostCert))
	if err != nil {
		t.Fatal(err)
	}
	certs, err := hostidentity.ParseCertificates(certPEM)
	if err != nil || len(certs) == 0 {
		t.Fatalf("parse the host certificate: %v", err)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("the host certificate does not chain: %v", err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if certPub, _ := x509.MarshalPKIXPublicKey(certs[0].PublicKey); !bytes.Equal(pub, certPub) {
		t.Fatal("the host key does not match the host certificate")
	}
	if _, _, err := labpki.LoadGrantAnchor(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := labpki.ClientTLS(dir); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", p, fi.Mode())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestGenerateRefusesBadInput: no output directory, or a host name that is
// not a valid URI identity, is refused before anything is written.
func TestGenerateRefusesBadInput(t *testing.T) {
	if _, err := labpki.Generate("", labpki.Options{}); err == nil {
		t.Fatal("no output directory was accepted")
	}
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := labpki.Generate(dir, labpki.Options{Host: "Not A Name"}); err == nil {
		t.Fatal("an invalid host name was accepted")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a refused generation wrote %s", dir)
	}
}

// TestGenerateRefusesExistingContent: a directory that is not empty (a file,
// or a symbolic link planted where a key will go), an output path that is a
// symbolic link, or a file, is refused, and nothing is written; an existing
// empty directory is accepted and made private.
func TestGenerateRefusesExistingContent(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	nonEmpty := filepath.Join(root, "nonempty")
	if err := os.Mkdir(nonEmpty, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(root, "planted")
	if err := os.MkdirAll(filepath.Join(planted, labpki.DirSigner), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(planted, labpki.DirSigner, trust.FileHostKey)); err != nil {
		t.Fatal(err)
	}
	emptyTarget := filepath.Join(root, "empty-target")
	if err := os.Mkdir(emptyTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(emptyTarget, link); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{nonEmpty, planted, link, victim} {
		if _, err := labpki.Generate(out, labpki.Options{}); err == nil {
			t.Errorf("%s was accepted", out)
		}
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "keep" {
		t.Fatalf("the symbolic link target changed: %q %v", data, err)
	}
	if entries, _ := os.ReadDir(emptyTarget); len(entries) != 0 {
		t.Fatalf("Generate wrote through a symbolic link: %v", entries)
	}

	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := labpki.Generate(empty, labpki.Options{}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{empty, filepath.Join(empty, labpki.DirTrust), filepath.Join(empty, labpki.DirProvider)} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi.Mode(), err)
		}
	}
}

// TestIssueProviderClient: a client certificate minted under the lab
// Provider issuer chains to it, for client authentication, with the given
// URI only.
func TestIssueProviderClient(t *testing.T) {
	dir := t.TempDir()
	if _, err := labpki.Generate(dir, labpki.Options{}); err != nil {
		t.Fatal(err)
	}
	uri := labpki.ProviderURI(labpki.DefaultTrustDomain, "other", labpki.ProviderUID)
	c, err := labpki.IssueProviderClient(dir, uri)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, labpki.DirTrust, trust.FileProviderCA))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("the minted client does not chain: %v", err)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != uri {
		t.Fatalf("URIs %v", leaf.URIs)
	}
}
