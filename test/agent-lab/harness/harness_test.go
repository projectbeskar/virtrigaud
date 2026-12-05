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

package harness_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/attest/attesttest"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
	agentv1 "github.com/projectbeskar/virtrigaud/proto/rpc/agent/v1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/harness"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// logBuffer collects the agent's log lines, printed when a test fails.
type logBuffer struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBuffer) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, prefix+" "+args)
	}, funcr.Options{})
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// testCtx is a context bounded for one test.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// pristine is one harness directory, initialised once for the tests that
// only read it and copied for those that start the agent on it.
var pristine struct {
	once sync.Once
	dir  string
	err  error
	logs logBuffer
}

// pristineDir returns the shared initialised harness directory.
func pristineDir(t *testing.T) string {
	t.Helper()
	if os.Getuid() == 0 {
		// On CI a root runner would silently skip the harness suite: fail.
		if os.Getenv("CI") != "" {
			t.Fatal("running as root on CI: the in-process agent and signer refuse root, so this suite cannot run; use an unprivileged runner")
		}
		t.Skip("the in-process agent and signer refuse root; run as an unprivileged user")
	}
	pristine.once.Do(func() {
		root, err := os.MkdirTemp("", "harness-test-")
		if err != nil {
			pristine.err = err
			return
		}
		pristine.dir = filepath.Join(root, "h")
		_, pristine.err = harness.Init(context.Background(), pristine.dir, harness.InitOptions{Log: pristine.logs.logger()})
	})
	if pristine.err != nil {
		t.Fatalf("init: %v\n%s", pristine.err, pristine.logs.String())
	}
	return pristine.dir
}

func TestMain(m *testing.M) {
	code := m.Run()
	if pristine.dir != "" {
		_ = os.RemoveAll(filepath.Dir(pristine.dir))
	}
	os.Exit(code)
}

// copyTree copies the directory tree src into dst (created), keeping modes:
// what a crash image of a directory is, file by file.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.MkdirAll(to, fi.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(to, fi.Mode().Perm())
		case fi.Mode().IsRegular():
			data, err := os.ReadFile(p) // #nosec G304 -- a test directory
			if err != nil {
				return err
			}
			return os.WriteFile(to, data, fi.Mode().Perm())
		}
		return nil // sockets and other special files are not part of an image
	})
	if err != nil {
		t.Fatal(err)
	}
}

// image copies the pristine harness directory and returns the copy: a crash
// image of the pristine state, taken after a graceful stop.
func image(t *testing.T) *harness.Fixture {
	t.Helper()
	src := pristineDir(t)
	dst := filepath.Join(t.TempDir(), "h")
	copyTree(t, src, dst)
	f, err := harness.Load(dst)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// TestInitWritesAPristineEnrolledState: Init leaves a loadable harness
// directory whose manifest records the pristine position the agent signed,
// a provisioned state directory holding an enrolled store, and refuses a
// directory that is not empty.
func TestInitWritesAPristineEnrolledState(t *testing.T) {
	dir := pristineDir(t)
	f, err := harness.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := f.Manifest
	if m.Version != harness.ManifestVersion || m.Host == "" || m.Pool != harness.PoolName || m.Pristine == nil || m.Pristine.Seq == 0 {
		t.Fatalf("manifest %+v", m)
	}
	want, err := hostidentity.HostURI("lab.example.test", "hosts", m.Host)
	if err != nil || m.HostURI != want {
		t.Fatalf("host URI %q, want %q (%v)", m.HostURI, want, err)
	}
	for _, p := range []string{filepath.Join(f.StateDir(), hostcheck.HostMarkerFile), filepath.Join(f.StateDir(), "pki", "host.crt"),
		filepath.Join(f.StateDir(), journal.StoreFile)} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("the pristine state lacks %s: %v", p, err)
		}
	}
	if fi, err := os.Stat(f.StateDir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state directory: %v %v", fi, err)
	}
	if _, err := harness.Init(testCtx(t), dir, harness.InitOptions{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Init over a harness directory: %v", err)
	}
	if _, err := harness.Load(t.TempDir()); err == nil {
		t.Fatal("Load of an empty directory succeeded")
	}
}

// TestCrashImageReachesReady: the real agent start-up, started on a copy of
// the pristine state with the fakestorage executor, awaits its attestation,
// applies the harness Provider's attestation at the store's own position
// and reaches READY; its signed position is at or after the pristine one.
func TestCrashImageReachesReady(t *testing.T) {
	f := image(t)
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var logs logBuffer
	var events []harness.Event
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{Log: logs.logger()},
		harness.RunOptions{Emit: func(e harness.Event) { events = append(events, e) }})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = a.Stop() })
	if ev.Event != harness.EventStarted || ev.State != harness.StateReady {
		t.Fatalf("final event %+v\n%s", ev, logs.String())
	}
	if len(events) != 3 || events[0].Event != harness.EventAwaiting || events[1].Event != harness.EventAttested ||
		events[1].Outcome != harness.OutcomeApplied {
		t.Fatalf("events %+v", events)
	}
	if ev.Position.StoreID != f.Manifest.Pristine.StoreID || ev.Position.Seq < f.Manifest.Pristine.Seq {
		t.Fatalf("position %+v before the pristine %+v", ev.Position, f.Manifest.Pristine)
	}
	ready := false
	for _, n := range a.Notifications() {
		if strings.HasPrefix(n, "READY=1") && !strings.Contains(n, "awaiting attestation") {
			ready = true
		}
	}
	if !ready {
		t.Fatalf("no READY=1 for the end of the start-up: %v", a.Notifications())
	}
	if err := a.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := a.Stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
}

// TestRecordedLedgerReachesReady: an attestation at the pristine position
// the manifest recorded (a ledger behind the store) is applied.
func TestRecordedLedgerReachesReady(t *testing.T) {
	f := image(t)
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var logs logBuffer
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{Log: logs.logger()},
		harness.RunOptions{Attest: harness.AttestOptions{Ledger: f.Manifest.Pristine}})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = a.Stop() })
	if ev.Event != harness.EventStarted || ev.State != harness.StateReady {
		t.Fatalf("final event %+v\n%s", ev, logs.String())
	}
}

// otherAnchorSigner is an attestation grant signer under a grant anchor the
// agent's trust configuration does not hold.
func otherAnchorSigner(t *testing.T) *attesttest.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "forged grant anchor"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	s, err := attesttest.NewSigner(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestForgedAttestationIsRefused: an attestation grant signed under another
// grant anchor is refused by the agent, which keeps awaiting an attestation
// and stays UNATTESTED; the fixture's Provider then attests it and it
// reaches READY.
func TestForgedAttestationIsRefused(t *testing.T) {
	f := image(t)
	forged, err := harness.NewProvider(f, harness.ProviderOptions{Grants: otherAnchorSigner(t)})
	if err != nil {
		t.Fatal(err)
	}
	var logs logBuffer
	a, ev, err := harness.RunToStart(testCtx(t), forged, harness.AgentOptions{Log: logs.logger()}, harness.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, logs.String())
	}
	t.Cleanup(func() { _ = a.Stop() })
	if ev.Event != harness.EventAttested || ev.Outcome != harness.OutcomeRefused {
		t.Fatalf("forged attestation: %+v\n%s", ev, logs.String())
	}
	good, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cc, err := good.Dial(a.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	obs, err := good.Hello(testCtx(t), cc)
	if err != nil || obs.State != harness.StateUnattested {
		t.Fatalf("after the forged attestation: %+v %v", obs, err)
	}
	select {
	case s := <-a.Started():
		t.Fatalf("the start-up ended (%v) after a forged attestation", s)
	default:
	}
	res, err := good.Attest(testCtx(t), cc, harness.AttestOptions{})
	if err != nil || res.Outcome != harness.OutcomeApplied {
		t.Fatalf("attestation: %+v %v\n%s", res, err, logs.String())
	}
	select {
	case s := <-a.Started():
		if s != providerv1.AgentState_AGENT_STATE_READY {
			t.Fatalf("state %v", s)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the start-up did not end\n%s", logs.String())
	}
}

// TestWrongContinuityIsQuarantined: an attestation at a ledger position the
// store does not hold (ahead of its chain, or another head at its position)
// is not accepted: the agent quarantines its store, the start-up ends
// QUARANTINED, and the quarantine survives a restart.
func TestWrongContinuityIsQuarantined(t *testing.T) {
	for _, c := range []struct {
		name   string
		edit   func(*providerv1.LedgerPosition)
		reason journal.LostReason
	}{
		{"ahead", func(l *providerv1.LedgerPosition) { l.Seq += 10 }, journal.LostLedgerAhead},
		{"other head", func(l *providerv1.LedgerPosition) { l.Head[0] ^= 0xff }, journal.LostLedgerMismatch},
		{"other store", func(l *providerv1.LedgerPosition) { l.StoreId[0] ^= 0xff }, journal.LostLedgerStoreMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := image(t)
			p, err := harness.NewProvider(f, harness.ProviderOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var logs logBuffer
			var events []harness.Event
			a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{Log: logs.logger()},
				harness.RunOptions{Attest: harness.AttestOptions{EditLedger: c.edit}, Emit: func(e harness.Event) { events = append(events, e) }})
			if err != nil {
				t.Fatalf("run: %v\n%s", err, logs.String())
			}
			if ev.Event != harness.EventStarted || ev.State != harness.StateQuarantined {
				t.Fatalf("final event %+v\n%s", ev, logs.String())
			}
			if len(events) < 2 || events[1].Outcome != harness.OutcomeQuarantined || events[1].Reason != string(c.reason) {
				t.Fatalf("events %+v", events)
			}
			if err := a.Stop(); err != nil {
				t.Fatal(err)
			}
			a, ev, err = harness.RunToStart(testCtx(t), p, harness.AgentOptions{Log: logs.logger()}, harness.RunOptions{})
			if err != nil {
				t.Fatalf("restart: %v\n%s", err, logs.String())
			}
			t.Cleanup(func() { _ = a.Stop() })
			if ev.Event != harness.EventStarted || ev.State != harness.StateQuarantined {
				t.Fatalf("restart: %+v", ev)
			}
		})
	}
}

// TestDamagedMarkerIsRefused: a crash image whose provisioning marker is
// gone is refused at start, as on a real host.
func TestDamagedMarkerIsRefused(t *testing.T) {
	f := image(t)
	if err := os.Remove(filepath.Join(f.StateDir(), hostcheck.HostMarkerFile)); err != nil {
		t.Fatal(err)
	}
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{}, harness.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ev.Event != harness.EventRefused || !errors.Is(a.Err(), daemon.ErrStartRefused) {
		t.Fatalf("event %+v, err %v", ev, a.Err())
	}
}

// TestServeAttestsAnAgentItDidNotStart: Serve, given only the agent's
// address, attests an agent that awaits its attestation and reports it
// ready.
func TestServeAttestsAnAgentItDidNotStart(t *testing.T) {
	f := image(t)
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var logs logBuffer
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{Log: logs.logger()}, harness.RunOptions{NoAttest: true})
	if err != nil || ev.Event != harness.EventAwaiting {
		t.Fatalf("run: %+v %v\n%s", ev, err, logs.String())
	}
	t.Cleanup(func() { _ = a.Stop() })
	var events []harness.Event
	final, err := p.Serve(testCtx(t), a.Addr(), harness.ServeOptions{Every: 50 * time.Millisecond, Once: true},
		func(e harness.Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if final.Event != harness.EventObserved || final.State != harness.StateReady {
		t.Fatalf("final %+v, events %+v\n%s", final, events, logs.String())
	}
	if len(events) < 2 || events[0].Event != harness.EventAttested || events[0].Outcome != harness.OutcomeApplied {
		t.Fatalf("events %+v", events)
	}
}

// TestServeReportsAForgedAttestation: Serve with a forged grant signer
// returns at the refused attestation.
func TestServeReportsAForgedAttestation(t *testing.T) {
	f := image(t)
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{}, harness.RunOptions{NoAttest: true})
	if err != nil || ev.Event != harness.EventAwaiting {
		t.Fatalf("run: %+v %v", ev, err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	forged, err := harness.NewProvider(f, harness.ProviderOptions{Grants: otherAnchorSigner(t)})
	if err != nil {
		t.Fatal(err)
	}
	final, err := forged.Serve(testCtx(t), a.Addr(), harness.ServeOptions{Every: 50 * time.Millisecond, Once: true}, func(harness.Event) {})
	if err != nil || final.Event != harness.EventAttested || final.Outcome != harness.OutcomeRefused {
		t.Fatalf("final %+v %v", final, err)
	}
}

// h2Preface is the HTTP/2 client connection preface: a gRPC server that
// accepted the TLS handshake answers it with its SETTINGS frame.
const h2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// randomNonce draws a 16-byte answer nonce.
func randomNonce(t *testing.T) []byte {
	t.Helper()
	n := make([]byte, 16)
	if _, err := rand.Read(n); err != nil {
		t.Fatal(err)
	}
	return n
}

// refusalOf is the status code of a refused call and the reason its
// ErrorInfo detail carries ("" when none).
func refusalOf(err error) (codes.Code, string) {
	st := status.Convert(err)
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return st.Code(), info.GetReason()
		}
	}
	return st.Code(), ""
}

// clientTLS trusts the fixture's real host identity issuer (so the client
// side of the handshake succeeds) and presents cert.
func clientTLS(t *testing.T, f *harness.Fixture, cert tls.Certificate) *tls.Config {
	t.Helper()
	roots, err := labpki.LoadHostCAPool(f.IdentityDir())
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"}, Certificates: []tls.Certificate{cert},
		InsecureSkipVerify: true, // #nosec G402 -- verified in VerifyConnection against the real host identity issuer
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no agent certificate")
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots})
			return err
		},
	}
}

// handshake connects to addr with cfg, sends the HTTP/2 preface and reads
// the first bytes: nil when the agent accepted the client, otherwise the
// error the read returned.
func handshake(t *testing.T, addr string, cfg *tls.Config) error {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cfg)
	if err != nil {
		// The client side verifies the agent first; with the real issuer
		// trusted it must pass, so a dial error is the test's own failure.
		t.Fatalf("client-side handshake: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(h2Preface)); err != nil {
		return err
	}
	buf := make([]byte, 9)
	_, err = conn.Read(buf)
	return err
}

// TestForeignProviderIsRefusedByTheAgent: with the client trusting the real
// host identity issuer, so that the client side of the TLS 1.3 handshake
// succeeds, the agent itself refuses a client certificate issued under
// another Provider issuer, and one from the right issuer whose Provider name
// is not in its allowed Provider list: the client reads the agent's TLS
// alert. A client of an allowed name but another Provider UID passes the
// handshake and is refused on every call. The lab Provider's own certificate
// is accepted, and the agent keeps awaiting its attestation throughout.
func TestForeignProviderIsRefusedByTheAgent(t *testing.T) {
	f := image(t)
	p, err := harness.NewProvider(f, harness.ProviderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, ev, err := harness.RunToStart(testCtx(t), p, harness.AgentOptions{}, harness.RunOptions{NoAttest: true})
	if err != nil || ev.Event != harness.EventAwaiting {
		t.Fatalf("run: %+v %v", ev, err)
	}
	t.Cleanup(func() { _ = a.Stop() })

	own, err := tls.LoadX509KeyPair(filepath.Join(f.IdentityDir(), labpki.DirProvider, labpki.FileClient),
		filepath.Join(f.IdentityDir(), labpki.DirProvider, labpki.FileKey))
	if err != nil {
		t.Fatal(err)
	}
	if err := handshake(t, a.Addr(), clientTLS(t, f, own)); err != nil {
		t.Fatalf("the lab Provider was refused: %v", err)
	}

	allowed := labpki.ProviderURI(labpki.DefaultTrustDomain, labpki.ProviderName, labpki.ProviderUID)
	foreignCA := hostidentitytest.NewCA(t)
	foreignIssuer, err := labpki.IssueClient(foreignCA, allowed)
	if err != nil {
		t.Fatal(err)
	}
	notAllowed, err := labpki.IssueProviderClient(f.IdentityDir(), labpki.ProviderURI(labpki.DefaultTrustDomain, "other", labpki.ProviderUID))
	if err != nil {
		t.Fatal(err)
	}
	// "remote error" is an alert the agent sent: the client side accepted
	// the agent before it.
	for _, c := range []struct {
		name  string
		cert  tls.Certificate
		alert string
	}{
		{"foreign issuer", foreignIssuer, "remote error: tls: unknown certificate authority"},
		{"name not allowed", notAllowed, "remote error: tls: bad certificate"},
	} {
		err := handshake(t, a.Addr(), clientTLS(t, f, c.cert))
		if err == nil || !strings.Contains(err.Error(), c.alert) {
			t.Errorf("%s: want the agent's alert %q, got %v", c.name, c.alert, err)
		}
	}

	otherUID, err := labpki.IssueProviderClient(f.IdentityDir(),
		labpki.ProviderURI(labpki.DefaultTrustDomain, labpki.ProviderName, "11111111-2222-4333-8444-555555555555"))
	if err != nil {
		t.Fatal(err)
	}
	cc, err := grpc.NewClient(a.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(clientTLS(t, f, otherUID))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx, cancel := context.WithTimeout(testCtx(t), 5*time.Second)
	defer cancel()
	_, err = agentv1.NewAgentServiceClient(cc).Hello(ctx, &agentv1.HelloRequest{AnswerNonce: randomNonce(t), CallerApiVersion: 1})
	if code, reason := refusalOf(err); code != codes.FailedPrecondition || reason != opstore.ReasonProviderMismatch {
		t.Fatalf("Hello from another Provider UID: %v (reason %q)", err, reason)
	}
	_, err = providerv1.NewHostAuthorityClient(cc).Challenge(ctx, &providerv1.ChallengeRequest{TargetHostId: f.Record.Host,
		AnswerNonce: randomNonce(t), Purpose: providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST})
	if code, reason := refusalOf(err); code != codes.FailedPrecondition || reason != opstore.ReasonProviderMismatch {
		t.Fatalf("Challenge from another Provider UID: %v (reason %q)", err, reason)
	}

	select {
	case s := <-a.Started():
		t.Fatalf("the start-up ended (%v)", s)
	default:
	}
	cco, err := p.Dial(a.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cco.Close() })
	if obs, err := p.Hello(ctx, cco); err != nil || obs.State != harness.StateUnattested {
		t.Fatalf("after the refusals: %+v %v", obs, err)
	}
}
