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

package cloudhypervisor

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A uid is claimed for one VM only: with one uid in the range, a second VM
// gets none; a VM keeps its claim, and gets it back after a release.
func TestUIDClaimExclusive(t *testing.T) {
	r, err := newRecords(t.TempDir(), 400000, 1)
	require.NoError(t, err)
	uid, err := r.claim("vm-a", "b1")
	require.NoError(t, err)
	assert.Equal(t, uint32(400000), uid)
	again, err := r.claim("vm-a", "b1")
	require.NoError(t, err)
	assert.Equal(t, uid, again, "a VM keeps its uid")
	_, err = r.claim("vm-b", "b2")
	assert.Error(t, err, "the only uid belongs to vm-a")
	got, c, ok, err := r.claimOf("vm-a")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, uid, got)
	assert.Equal(t, uidClaim{VM: "vm-a", Binding: "b1"}, c)
	_, err = r.claim("vm-a", "b9")
	assert.Error(t, err, "a claim is for one placement")

	assert.Error(t, r.release("vm-a", "b9"), "a claim of another placement is kept")
	require.NoError(t, r.release("vm-a", "b1"))
	uid, err = r.claim("vm-b", "b2")
	require.NoError(t, err)
	assert.Equal(t, uint32(400000), uid)
}

// Many VMs over a small range get pairwise distinct uids.
func TestUIDClaimsDistinct(t *testing.T) {
	r, err := newRecords(t.TempDir(), 500000, 8)
	require.NoError(t, err)
	seen := map[uint32]bool{}
	for i := 0; i < 8; i++ {
		uid, err := r.claim("vm-"+string(rune('a'+i)), "b")
		require.NoError(t, err)
		assert.False(t, seen[uid])
		seen[uid] = true
	}
	_, err = r.claim("vm-z", "b")
	assert.Error(t, err)
}

// The serial output is bounded: whatever the VMM writes, the space the file
// holds stays near the bound, and the tail is the newest bytes.
func TestSerialRingBound(t *testing.T) {
	dir := t.TempDir()
	const max = 64 << 10
	w, err := openSerial(dir)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	fi, err := os.Stat(filepath.Join(dir, SerialFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	chunk := bytes.Repeat([]byte("0123456789abcdef"), 1<<10) // 16 KiB
	for i := 0; i < 64; i++ {
		_, err := w.Write(chunk)
		require.NoError(t, err)
		require.NoError(t, trimSerial(dir, max))
	}
	_, err = w.WriteString("last line\n")
	require.NoError(t, err)
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(filepath.Join(dir, SerialFileName), &st))
	assert.LessOrEqual(t, st.Blocks*512, int64(max+len(chunk)+2*trimAlign), "the space held is bounded")
	assert.Greater(t, st.Size, int64(max), "the logical size keeps the writer's offsets")

	tail, err := serialTail(dir, 1<<20, max)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(tail), max, "a tail is at most the bound")
	assert.True(t, strings.HasSuffix(string(tail), "last line\n"))
	small, err := serialTail(dir, 10, max)
	require.NoError(t, err)
	assert.Equal(t, "last line\n", string(small))
}

// A missing serial file has an empty tail; a symbolic link is never
// followed.
func TestSerialNoFollow(t *testing.T) {
	dir := t.TempDir()
	tail, err := serialTail(dir, 10, 100)
	require.NoError(t, err)
	assert.Empty(t, tail)
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("secret"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, SerialFileName)))
	_, err = serialTail(dir, 10, 100)
	assert.Error(t, err)
	_, err = openSerial(dir)
	assert.Error(t, err)
	assert.Error(t, trimSerial(dir, 1))
}

// self is this process's identity: the peer of a socket it listens on.
func self() *Peer {
	return &Peer{UID: uint32(os.Geteuid())} // #nosec G115 -- an euid fits
}

// Every connection's peer credentials must be the expected listener's uid:
// a socket listened on under another uid is refused before any request is
// sent, and a client without an expected peer is refused.
func TestClientPeerCredentials(t *testing.T) {
	var calls int
	sock := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"version":"v"}`))
	})
	_, err := NewClient(sock, ClientOptions{})
	assert.ErrorIs(t, err, ErrPeer)
	c, err := NewClient(sock, ClientOptions{Peer: &Peer{UID: self().UID + 1}})
	require.NoError(t, err)
	_, err = c.Ping(context.Background())
	assert.ErrorIs(t, err, ErrPeer)
	assert.Zero(t, calls, "no request reached a refused peer")
	c, err = NewClient(sock, ClientOptions{Peer: self()})
	require.NoError(t, err)
	_, err = c.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

// helperSockEnv names the socket TestHelperAPIListener listens on when it
// runs as a child process.
const helperSockEnv = "VIRTRIGAUD_CH_TEST_LISTENER_SOCK"

// TestHelperAPIListener is not a test: run as a child process (with
// helperSockEnv set), it listens on the socket and answers vmm.ping with
// its own pid until its standard input closes.
func TestHelperAPIListener(t *testing.T) {
	sock := os.Getenv(helperSockEnv)
	if sock == "" {
		t.Skip("only as a child process")
	}
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // #nosec G112 -- a test server on a unix socket
		_, _ = w.Write([]byte(`{"version":"v","pid":` + strconv.Itoa(os.Getpid()) + `}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = srv.Close()
}

// After an agent restart, the VMM serves a socket another (earlier) agent
// process listened on: the peer's pid is not this process's, and the
// connection is still accepted, for the peer's uid is the agent's.
func TestClientPeerAfterRestart(t *testing.T) {
	d, err := os.MkdirTemp("", "chp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	sock := filepath.Join(d, APISocketName)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperAPIListener$") // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), helperSockEnv+"="+sock)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })

	c, err := NewClient(sock, ClientOptions{Peer: self()})
	require.NoError(t, err)
	var p Ping
	require.Eventually(t, func() bool {
		p, err = c.Ping(context.Background())
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "ping: %v", err)
	assert.NotEqual(t, int64(os.Getpid()), p.PID, "the listener is another process")
	assert.Equal(t, int64(cmd.Process.Pid), p.PID)

	other, err := NewClient(sock, ClientOptions{Peer: &Peer{UID: self().UID + 1}})
	require.NoError(t, err)
	_, err = other.Ping(context.Background())
	assert.ErrorIs(t, err, ErrPeer, "another uid is still refused")
}

// The agent's API socket directories are private: a symbolic link, a
// directory another can reach, or a file in their place is refused.
func TestOwnDir(t *testing.T) {
	base := t.TempDir()
	good := filepath.Join(base, "good")
	require.NoError(t, ownDir(good))
	require.NoError(t, ownDir(good), "an existing private directory")
	open := filepath.Join(base, "open")
	require.NoError(t, os.Mkdir(open, 0o700))
	require.NoError(t, os.Chmod(open, 0o750))
	assert.Error(t, ownDir(open))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(good, link))
	assert.Error(t, ownDir(link))
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	assert.Error(t, ownDir(file))
}

// The serial output must be a regular file: a FIFO in its place (with or
// without a reader) is refused at once, never blocking the agent, and so is
// a directory. The descriptor the VMM gets is blocking.
func TestSerialRegularOnly(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, SerialFileName)
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	_, err := openSerial(dir)
	assert.Error(t, err, "a FIFO without a reader")
	r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- a test FIFO
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	done := make(chan error, 1)
	go func() { _, err := openSerial(dir); done <- err }()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, "not a regular file", "a FIFO with a reader")
	case <-time.After(5 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}

	dir2 := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir2, SerialFileName), 0o700))
	_, err = openSerial(dir2)
	assert.Error(t, err)

	f, err := openSerial(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	fl, err := unixFcntlFlags(f)
	require.NoError(t, err)
	assert.Zero(t, fl&syscall.O_NONBLOCK, "a blocking descriptor for the VMM")
}

func unixFcntlFlags(f *os.File) (int, error) {
	fl, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(fl), nil
}

// serve answers every request on a temporary unix socket with h.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	d, err := os.MkdirTemp("", "chc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	sock := filepath.Join(d, APISocketName)
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: h} // #nosec G112 -- a test server on a unix socket
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// The client refuses a response larger than its bound, never decodes it,
// and accepts one at the bound.
func TestClientResponseBound(t *testing.T) {
	sock := serve(t, func(w http.ResponseWriter, r *http.Request) {
		pad := MaxResponseBytes - len(`{"version":"v","x":""}`)
		if r.URL.Path == "/api/v1/vm.info" {
			pad++
		}
		_, _ = w.Write([]byte(`{"version":"v","x":"` + strings.Repeat("y", pad) + `"}`))
	})
	c, err := NewClient(sock, ClientOptions{Peer: self()})
	require.NoError(t, err)
	p, err := c.Ping(context.Background())
	require.NoError(t, err, "a response at the bound is read")
	assert.Equal(t, "v", p.Version)
	_, err = c.Info(context.Background())
	assert.ErrorIs(t, err, ErrResponseTooLarge)
}

// Every call is bounded by its timeout; an error answer carries no control
// characters; 404 on vm.info is "not created"; an unknown state is refused.
func TestClientTimeoutsAndErrors(t *testing.T) {
	sock := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/vm.boot":
			<-r.Context().Done()
		case "/api/v1/vm.reboot":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte("bad\x1b[31mstate\n"))
		case "/api/v1/vm.info":
			if r.Header.Get("X-Unknown") != "" {
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/vm.shutdown":
			http.Redirect(w, r, "http://example.com/", http.StatusFound)
		}
	})
	c, err := NewClient(sock, ClientOptions{RequestTimeout: 100 * time.Millisecond, BootTimeout: 150 * time.Millisecond, Peer: self()})
	require.NoError(t, err)
	start := time.Now()
	assert.Error(t, c.Boot(context.Background()))
	assert.Less(t, time.Since(start), 2*time.Second)
	err = c.Reboot(context.Background())
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, 409, se.Code)
	assert.NotContains(t, se.Text, "\x1b")
	_, err = c.Info(context.Background())
	assert.ErrorIs(t, err, ErrNotCreated)
	require.ErrorAs(t, c.Shutdown(context.Background()), &se, "a redirect is never followed")
	assert.Equal(t, http.StatusFound, se.Code)

	unknown := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"state":"Weird"}`)) })
	c2, err := NewClient(unknown, ClientOptions{Peer: self()})
	require.NoError(t, err)
	_, err = c2.Info(context.Background())
	assert.ErrorContains(t, err, "unknown state")
}

// The VMM's serial output is a pipe the agent drains into its bounded file:
// the VMM gets a write end, never the file, and the drain ends with the
// last write end.
func TestSerialPipeDrained(t *testing.T) {
	dir := t.TempDir()
	w, err := startSerial(dir, limitsFor(1<<20, DefaultSerialRateBytes), nil)
	require.NoError(t, err)
	var st syscall.Stat_t
	require.NoError(t, syscall.Fstat(int(w.Fd()), &st))
	require.Equal(t, uint32(syscall.S_IFIFO), st.Mode&syscall.S_IFMT, "the VMM gets a pipe, never the file")
	_, err = w.WriteString("guest says hello\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool {
		tail, err := serialTail(dir, 100, 1<<20)
		return err == nil && string(tail) == "guest says hello\n"
	}, 5*time.Second, 5*time.Millisecond)
}

// The drain keeps the file to its bound by itself, with no periodic trim:
// after megabytes through the pipe the space held stays near the bound, and
// the newest bytes are kept.
func TestDrainBoundsWithoutTrim(t *testing.T) {
	dir := t.TempDir()
	const max = 64 << 10
	w, err := startSerial(dir, outputLimits{max: max, rate: 1 << 40, burst: 1 << 40, now: time.Now}, nil)
	require.NoError(t, err)
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 1<<10) // 16 KiB
	const total = 256 * (16 << 10)
	for i := 0; i < 256; i++ {
		_, err := w.Write(chunk)
		require.NoError(t, err)
	}
	_, err = w.WriteString("last line\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	path := filepath.Join(dir, SerialFileName)
	var st syscall.Stat_t
	require.Eventually(t, func() bool {
		return syscall.Stat(path, &st) == nil && st.Size == total+int64(len("last line\n"))
	}, 10*time.Second, 5*time.Millisecond)
	assert.LessOrEqual(t, st.Blocks*512, int64(max+drainStep+drainBuf+2*trimAlign), "the drain alone bounds the space held")
	tail, err := serialTail(dir, 10, max)
	require.NoError(t, err)
	assert.Equal(t, "last line\n", string(tail))
}

// testClock is a clock that moves only when the drain waits; release ends
// the waits that block.
type testClock struct {
	mu      sync.Mutex
	t       time.Time
	waits   int
	block   chan struct{}
	waiting chan struct{}
}

func newTestClock(blocking bool) *testClock {
	c := &testClock{t: time.Unix(1000, 0), waiting: make(chan struct{}, 1)}
	if blocking {
		c.block = make(chan struct{})
	}
	return c
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) wait(d time.Duration) {
	c.mu.Lock()
	c.waits++
	c.mu.Unlock()
	if c.block != nil {
		select {
		case c.waiting <- struct{}{}:
		default:
		}
		<-c.block
	}
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Out of tokens the drain stops reading: the VMM's output stays in its pipe,
// the pipe fills, and the VMM's non-blocking writes fail with EAGAIN (the
// writer never blocks, and the agent spends nothing on the flood). Only the
// burst reaches the file until tokens come back; the drain then resumes
// with a marker that output was limited.
func TestDrainPausesAtRate(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock(true)
	w, err := startSerial(dir, outputLimits{max: 1 << 20, rate: 4096, burst: 8192, now: clock.now, wait: clock.wait}, nil)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	raw, err := w.SyscallConn()
	require.NoError(t, err)
	var fd int
	require.NoError(t, raw.Control(func(u uintptr) { fd = int(u) }))
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for i := 0; i < 4096; i++ { // 16 MiB: far more than the pipe holds
			if _, err := unix.Write(fd, buf); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, unix.EAGAIN, "the full pipe fails the VMM's write")
	case <-time.After(10 * time.Second):
		t.Fatal("the writer blocked")
	}
	select {
	case <-clock.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never paused")
	}
	path := filepath.Join(dir, SerialFileName)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(8192), fi.Size(), "only the burst is read while out of tokens")

	close(clock.block) // tokens come back
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(b), "[virtrigaud: output paused, limited to 4096 bytes/s")
	}, 10*time.Second, 5*time.Millisecond, "the drain resumes with a marker")
}

// eagainReader answers EAGAIN before its data, as a descriptor the poller
// does not wait on can.
type eagainReader struct {
	n    int
	data []byte
}

func (r *eagainReader) Read(p []byte) (int, error) {
	if r.n > 0 {
		r.n--
		return 0, &os.PathError{Op: "read", Path: "pipe", Err: unix.EAGAIN}
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *eagainReader) Close() error { return nil }

// A read that answers EAGAIN is retried after a wait, never taken for the
// pipe's end: the data behind it still reaches the file.
func TestDrainRetriesEAGAIN(t *testing.T) {
	dir := t.TempDir()
	out, err := openOutput(dir, SerialFileName)
	require.NoError(t, err)
	clock := newTestClock(false)
	drainOutput(&eagainReader{n: 3, data: []byte("still here\n")}, out,
		outputLimits{max: 1 << 20, rate: 1 << 20, burst: 1 << 20, now: clock.now, wait: clock.wait, name: "test"})
	b, err := os.ReadFile(filepath.Join(dir, SerialFileName))
	require.NoError(t, err)
	assert.Equal(t, "still here\n", string(b))
	assert.Equal(t, 3, clock.waits, "one wait per EAGAIN")
}

// The VMM's write end is non-blocking: with the pipe full (nothing drains
// it, as while the agent is down), a write fails with EAGAIN at once and
// never blocks the writer.
func TestOutputWriteEndNeverBlocks(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = r.Close(); _ = w.Close() }()
	require.NoError(t, pipeWriteEnd(w))
	raw, err := w.SyscallConn()
	require.NoError(t, err)
	var fd int
	require.NoError(t, raw.Control(func(u uintptr) { fd = int(u) }))
	fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	require.NoError(t, err)
	require.NotZero(t, fl&unix.O_NONBLOCK, "the VMM's write end is non-blocking")
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64<<10)
		for i := 0; i < 1024; i++ { // far more than any pipe holds
			if _, err := unix.Write(fd, buf); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, unix.EAGAIN, "a full pipe fails the write")
	case <-time.After(5 * time.Second):
		t.Fatal("a write to a full pipe blocked")
	}
}
