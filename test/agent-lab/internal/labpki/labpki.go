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

// Package labpki writes and reads the throw-away identity of a per-host agent
// on a disposable test host: a trust configuration, a host key and
// certificate carrying a first-epoch enrolment record, a lab Provider client
// identity and the lab grant anchor with its key. It is test tooling, never
// part of a release: every key it writes is a lab key.
//
// The layout under a lab identity directory is:
//
//	trust/host-ca.pem, trust/provider-ca.pem, trust/grant-anchors.pem,
//	trust/provider-sans      the trust configuration (install root-owned)
//	signer/host.key          the host private key (for the signer's user)
//	pki/host.crt             the host certificate (for the agent's user)
//	host-id                  the provisioning marker (the host URI)
//	provider/client.crt, provider/client.key, provider/host-ca.pem
//	                         the lab Provider's client identity
//	provider/grant-ca.pem, provider/grant-ca.key
//	                         the lab grant anchor and its key
//	provider/provider-ca.key the lab Provider issuer's key (for tests that
//	                         mint other Provider client certificates)
//	provider/record.json     the enrolment record the host certificate carries
package labpki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
)

// Fixed names of the lab identity.
const (
	// DefaultTrustDomain is the lab trust domain.
	DefaultTrustDomain = "lab.example.test"
	// DefaultHost is the default host name in the host's URI identity.
	DefaultHost = "host-a"
	// HostNamespace is the namespace of the host's URI identity.
	HostNamespace = "hosts"
	// ProviderNamespace is the lab Provider's namespace.
	ProviderNamespace = "infra"
	// ProviderName is the lab Provider's name.
	ProviderName = "ch"
	// ProviderUID is the lab Provider's UID, which the enrolment record
	// names.
	ProviderUID = "0b7a1c3e-1111-4222-8333-944455556666"
)

// Layout of a lab identity directory.
const (
	// DirTrust is the trust configuration directory.
	DirTrust = "trust"
	// DirSigner holds the host private key for the signer.
	DirSigner = "signer"
	// DirPKI holds the host certificate for the agent.
	DirPKI = "pki"
	// DirProvider holds the lab Provider's identity and the grant anchor.
	DirProvider = "provider"
	// FileHostID is the provisioning marker.
	FileHostID = "host-id"
	// FileClient is the Provider's client certificate.
	FileClient = "client.crt"
	// FileKey is the Provider's client key.
	FileKey = "client.key"
	// FileGrantCA is the lab grant anchor.
	FileGrantCA = "grant-ca.pem"
	// FileGrantKey is the lab grant anchor's private key.
	FileGrantKey = "grant-ca.key"
	// FileProviderCAKey is the lab Provider issuer's private key.
	FileProviderCAKey = "provider-ca.key"
	// FileRecord is the enrolment record (Record, JSON).
	FileRecord = "record.json"
)

// Record is what a lab Provider needs of the enrolment: the host name and the
// record the host certificate carries.
type Record struct {
	// Host is the host's name in its URI identity.
	Host string `json:"host"`
	// ProviderUID is the Provider the host is enrolled with.
	ProviderUID string `json:"providerUid"`
	// EnrolmentID is the enrolment identifier.
	EnrolmentID []byte `json:"enrolmentId"`
	// InstallID is the manager installation identifier.
	InstallID []byte `json:"installId"`
}

// Options configures Generate.
type Options struct {
	// Host is the host's name in its URI identity; empty uses DefaultHost.
	Host string
	// TrustDomain is the trust domain; empty uses DefaultTrustDomain.
	TrustDomain string
}

// errT adapts the test helpers of hostidentitytest to a function that
// returns an error: Fatalf records the failure and ends the goroutine that
// runs the helpers (see collect).
type errT struct{ err error }

// Helper implements hostidentitytest.T.
func (*errT) Helper() {}

// Fatalf implements hostidentitytest.T.
func (t *errT) Fatalf(format string, args ...any) {
	t.err = fmt.Errorf(format, args...)
	runtime.Goexit()
}

// collect runs fn with a T whose Fatalf ends fn, on a goroutine of its own
// that it waits for, and returns the failure fn recorded, if any.
func collect(fn func(t hostidentitytest.T) error) error {
	t := &errT{}
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = fn(t)
	}()
	<-done
	if t.err != nil {
		return t.err
	}
	return err
}

// file is one file of the layout.
type file struct {
	path string
	data []byte
}

// Generate writes a complete lab identity under out and returns the host URI.
// out is created, or must be an empty directory that is not a symbolic link;
// directories are made mode 0700 and every file is created new, mode 0600,
// never through a symbolic link. The host certificate carries a first-epoch enrolment record for
// ProviderUID, so a development agent enrols a fresh store from it.
func Generate(out string, o Options) (string, error) {
	if out == "" {
		return "", errors.New("generate a lab identity: no output directory")
	}
	if o.Host == "" {
		o.Host = DefaultHost
	}
	if o.TrustDomain == "" {
		o.TrustDomain = DefaultTrustDomain
	}
	hostURI, err := hostidentity.HostURI(o.TrustDomain, HostNamespace, o.Host)
	if err != nil {
		return "", fmt.Errorf("host URI: %w", err)
	}
	installID, err := hostidentity.NewEnrolmentID(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("draw an installation identifier: %w", err)
	}
	enrolmentID, err := hostidentity.NewEnrolmentID(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("draw an enrolment identifier: %w", err)
	}
	var files []file
	if err := collect(func(t hostidentitytest.T) error {
		var gerr error
		files, gerr = generate(t, o, hostURI, hostidentity.Record{
			EnrolmentID: enrolmentID, ProviderUID: ProviderUID, InstallID: installID, Mode: hostidentity.ModeIdentity,
		})
		return gerr
	}); err != nil {
		return "", fmt.Errorf("generate a lab identity: %w", err)
	}
	if err := prepareOut(out); err != nil {
		return "", fmt.Errorf("generate a lab identity: %w", err)
	}
	for _, f := range files {
		if err := writeNew(out, f); err != nil {
			return "", fmt.Errorf("generate a lab identity: %w", err)
		}
	}
	return hostURI, nil
}

// Modes of what Generate creates.
const (
	modeDir  os.FileMode = 0o700
	modeFile os.FileMode = 0o600
)

// prepareOut creates out (mode 0700) or accepts it when it is an existing
// empty directory that is not a symbolic link, which it then makes 0700.
func prepareOut(out string) error {
	fi, err := os.Lstat(out)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(out, modeDir); err != nil {
			return fmt.Errorf("create %s: %w", out, err)
		}
	case err != nil:
		return fmt.Errorf("inspect %s: %w", out, err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link", out)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", out)
	default:
		entries, err := os.ReadDir(out)
		if err != nil {
			return fmt.Errorf("read %s: %w", out, err)
		}
		if len(entries) > 0 {
			return fmt.Errorf("%s is not empty", out)
		}
	}
	if err := os.Chmod(out, modeDir); err != nil { // #nosec G302 -- a directory (0700): only its owner may list or enter it
		return fmt.Errorf("chmod %s: %w", out, err)
	}
	return nil
}

// writeNew writes f under out as a new private file: its directories are
// created mode 0700, and the file is created exclusively, never through a
// symbolic link.
func writeNew(out string, f file) error {
	p := filepath.Join(out, f.path)
	d := out
	for _, part := range strings.Split(filepath.Dir(f.path), string(filepath.Separator)) {
		if part == "." || part == "" {
			continue
		}
		d = filepath.Join(d, part)
		if err := os.Mkdir(d, modeDir); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create %s: %w", d, err)
		}
		if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", d)
		}
	}
	w, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, modeFile) // #nosec G304 -- a path under the lab output directory
	if err != nil {
		return fmt.Errorf("create %s: %w", p, err)
	}
	if _, err := w.Write(f.data); err != nil {
		_ = w.Close()
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

// ProviderURI is the client URI of the Provider name in the lab namespace of
// trustDomain with uid, as a Provider client certificate carries it.
func ProviderURI(trustDomain, name, uid string) string {
	return trust.ProviderIdentity{TrustDomain: trustDomain, Namespace: ProviderNamespace, Name: name}.String() + "/" + uid
}

// IssueProviderClient issues a new client certificate under the lab Provider
// issuer of the identity under dir, with uri as its only URI name, for tests
// of the agent's Provider authorization.
func IssueProviderClient(dir, uri string) (tls.Certificate, error) {
	b, err := readPEM(filepath.Join(dir, DirTrust, trust.FileProviderCA))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read the Provider issuer: %w", err)
	}
	caCert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse the Provider issuer: %w", err)
	}
	caKey, err := readKey(filepath.Join(dir, DirProvider, FileProviderCAKey))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read the Provider issuer key: %w", err)
	}
	return IssueClient(&hostidentitytest.CA{Cert: caCert, Key: caKey}, uri)
}

// IssueClient issues a new client certificate under ca with uri as its only
// URI name.
func IssueClient(ca *hostidentitytest.CA, uri string) (tls.Certificate, error) {
	var certPEM, keyPEM []byte
	if err := collect(func(t hostidentitytest.T) error {
		key := hostidentitytest.NewKey(t)
		csr := hostidentitytest.NewCSR(t, key, hostidentitytest.CSROptions{URIs: []string{uri}})
		certPEM = ca.Issue(t, csr, hostidentitytest.IssueOptions{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		var err error
		keyPEM, err = KeyPEM(key)
		return err
	}); err != nil {
		return tls.Certificate{}, fmt.Errorf("issue a client certificate: %w", err)
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("issue a client certificate: %w", err)
	}
	return c, nil
}

// generate issues every key and certificate of a lab identity.
func generate(t hostidentitytest.T, o Options, hostURI string, rec hostidentity.Record) ([]file, error) {
	hostCA, providerCA, grantCA := hostidentitytest.NewConstrainedCA(t, o.TrustDomain), hostidentitytest.NewCA(t), hostidentitytest.NewCA(t)
	hostKey := hostidentitytest.NewKey(t)
	csr := hostidentitytest.NewCSR(t, hostKey, hostidentitytest.CSROptions{URIs: hostidentity.RequestURIs(hostURI, rec)})
	hostCert := hostCA.Issue(t, csr, hostidentitytest.IssueOptions{})

	pid := trust.ProviderIdentity{TrustDomain: o.TrustDomain, Namespace: ProviderNamespace, Name: ProviderName}
	clientKey := hostidentitytest.NewKey(t)
	clientCSR := hostidentitytest.NewCSR(t, clientKey, hostidentitytest.CSROptions{URIs: []string{pid.String() + "/" + rec.ProviderUID}})
	clientCert := providerCA.Issue(t, clientCSR, hostidentitytest.IssueOptions{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})

	hostKeyPEM, err := KeyPEM(hostKey)
	if err != nil {
		return nil, err
	}
	clientKeyPEM, err := KeyPEM(clientKey)
	if err != nil {
		return nil, err
	}
	grantKeyPEM, err := KeyPEM(grantCA.Key)
	if err != nil {
		return nil, err
	}
	providerKeyPEM, err := KeyPEM(providerCA.Key)
	if err != nil {
		return nil, err
	}
	recJSON, err := json.Marshal(Record{Host: o.Host, ProviderUID: rec.ProviderUID, EnrolmentID: rec.EnrolmentID, InstallID: rec.InstallID})
	if err != nil {
		return nil, fmt.Errorf("encode the record: %w", err)
	}
	return []file{
		{filepath.Join(DirTrust, trust.FileHostCA), hostCA.PEM},
		{filepath.Join(DirTrust, trust.FileProviderCA), providerCA.PEM},
		{filepath.Join(DirTrust, trust.FileGrantAnchors), grantCA.PEM},
		{filepath.Join(DirTrust, trust.FileProviderSANs), []byte("# Providers this host serves\n" + pid.String() + "\n")},
		{filepath.Join(DirSigner, trust.FileHostKey), hostKeyPEM},
		{filepath.Join(DirPKI, trust.FileHostCert), hostCert},
		{FileHostID, []byte(hostURI + "\n")},
		{filepath.Join(DirProvider, FileClient), clientCert},
		{filepath.Join(DirProvider, FileKey), clientKeyPEM},
		{filepath.Join(DirProvider, trust.FileHostCA), hostCA.PEM},
		{filepath.Join(DirProvider, FileGrantCA), grantCA.PEM},
		{filepath.Join(DirProvider, FileGrantKey), grantKeyPEM},
		{filepath.Join(DirProvider, FileProviderCAKey), providerKeyPEM},
		{filepath.Join(DirProvider, FileRecord), recJSON},
	}, nil
}

// KeyPEM encodes a private key as PKCS #8 PEM.
func KeyPEM(key any) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// readPEM reads the first PEM block of the lab file at path.
func readPEM(path string) (*pem.Block, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- a lab path given on the command line
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, fmt.Errorf("%s is not PEM", path)
	}
	return b, nil
}

// readKey reads a PKCS #8 private key that can sign.
func readKey(path string) (crypto.Signer, error) {
	b, err := readPEM(path)
	if err != nil {
		return nil, err
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("the key in %s cannot sign", path)
	}
	return s, nil
}

// LoadRecord reads the enrolment record of the lab identity under dir.
func LoadRecord(dir string) (Record, error) {
	raw, err := os.ReadFile(filepath.Join(dir, DirProvider, FileRecord)) // #nosec G304 -- a lab path
	if err != nil {
		return Record{}, fmt.Errorf("read the record: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, fmt.Errorf("decode the record: %w", err)
	}
	return rec, nil
}

// LoadGrantAnchor reads the lab grant anchor and its key under dir.
func LoadGrantAnchor(dir string) (*x509.Certificate, crypto.Signer, error) {
	pdir := filepath.Join(dir, DirProvider)
	b, err := readPEM(filepath.Join(pdir, FileGrantCA))
	if err != nil {
		return nil, nil, fmt.Errorf("read the grant anchor: %w", err)
	}
	anchor, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse the grant anchor: %w", err)
	}
	key, err := readKey(filepath.Join(pdir, FileGrantKey))
	if err != nil {
		return nil, nil, fmt.Errorf("read the grant anchor key: %w", err)
	}
	return anchor, key, nil
}

// LoadHostKey reads the host private key under dir (the signer's key).
func LoadHostKey(dir string) (*ecdsa.PrivateKey, error) {
	k, err := readKey(filepath.Join(dir, DirSigner, trust.FileHostKey))
	if err != nil {
		return nil, fmt.Errorf("read the host key: %w", err)
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("the host key is not ECDSA")
	}
	return ek, nil
}

// LoadHostURI reads the provisioning marker under dir.
func LoadHostURI(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, FileHostID)) // #nosec G304 -- a lab path
	if err != nil {
		return "", fmt.Errorf("read the provisioning marker: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// LoadHostCAPool reads the host identity issuer the lab Provider verifies the
// agent against.
func LoadHostCAPool(dir string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(filepath.Join(dir, DirProvider, trust.FileHostCA)) // #nosec G304 -- a lab path
	if err != nil {
		return nil, fmt.Errorf("read the host identity issuer: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("no certificate in the host identity issuer file")
	}
	return roots, nil
}

// ClientTLS is the lab Provider's client TLS configuration: TLS 1.3, the
// Provider's client certificate, and the agent's certificate verified
// against the host identity issuer on every handshake.
func ClientTLS(dir string) (*tls.Config, error) {
	pdir := filepath.Join(dir, DirProvider)
	cert, err := tls.LoadX509KeyPair(filepath.Join(pdir, FileClient), filepath.Join(pdir, FileKey))
	if err != nil {
		return nil, fmt.Errorf("load the Provider identity: %w", err)
	}
	roots, err := LoadHostCAPool(dir)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// The agent's certificate carries URI names only, so the default
		// host name check cannot apply; the chain is verified below.
		// VerifyConnection runs on every handshake, resumed sessions included.
		InsecureSkipVerify: true, // #nosec G402 -- verified in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the agent sent no certificate")
			}
			leaf := cs.PeerCertificates[0]
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots}); err != nil {
				return fmt.Errorf("verify the agent's certificate: %w", err)
			}
			return nil
		},
	}, nil
}

// Dial connects to the agent at addr as the lab Provider of dir.
func Dial(dir, addr string) (*grpc.ClientConn, error) {
	cfg, err := ClientTLS(dir)
	if err != nil {
		return nil, err
	}
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	return cc, nil
}
