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

package server

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

// lingerPair returns a connection the throttle accepted and the client's end
// of it.
func lingerPair(t *testing.T, th *throttle) (*acceptedConn, net.Conn) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	client, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	c, err := th.listener(lis).Accept()
	if err != nil {
		t.Fatal(err)
	}
	a, ok := c.(*acceptedConn)
	if !ok {
		t.Fatalf("Accept returned %T", c)
	}
	t.Cleanup(func() { _ = a.Conn.Close() })
	return a, client
}

// waitLingering waits until n connections linger.
func waitLingering(t *testing.T, th *throttle, n int32, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for th.lingering.Load() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections lingering after %v, want %d", th.lingering.Load(), within, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newTestThrottle() *throttle {
	return newThrottle(Throttle{PerSourceRate: 1000, PerSourceBurst: 1000}, logr.Discard(), time.Now)
}

// TestOnlyARefusalAfterTheClientsLastFlightLingers: a handshake connection
// lingers when it fails after the client answered the server's flight; one
// that fails before (a silent client, the handshake cap, a client that
// stalls after its hello) or a connection whose handshake succeeded is
// closed outright.
func TestOnlyARefusalAfterTheClientsLastFlightLingers(t *testing.T) {
	cases := map[string]struct {
		wrote, flight, done, lingers bool
	}{
		"client answered the server's flight": {wrote: true, flight: true, lingers: true},
		"nothing written by the server":       {},
		"client stalled after the server":     {wrote: true},
		"handshake succeeded":                 {wrote: true, flight: true, done: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			th := newTestThrottle()
			a, _ := lingerPair(t, th)
			cn := &conn{Conn: a, t: th}
			cn.wrote.Store(tc.wrote)
			cn.flight.Store(tc.flight)
			cn.done.Store(tc.done)
			_ = cn.Close()
			if got := a.lingered.Load(); got != tc.lingers {
				t.Fatalf("lingered = %v, want %v", got, tc.lingers)
			}
		})
	}
}

// TestLingerReadsTheClientUntilItHangsUp: a lingering connection holds the
// write side shut, discards what the client sends and closes once the client
// hangs up; gRPC's own close of it does nothing meanwhile.
func TestLingerReadsTheClientUntilItHangsUp(t *testing.T) {
	th := newTestThrottle()
	a, client := lingerPair(t, th)
	a.linger()
	if err := a.Close(); err != nil {
		t.Fatalf("Close of a lingering connection: %v", err)
	}
	waitLingering(t, th, 1, time.Second)
	if _, err := client.Write([]byte("preface")); err != nil {
		t.Fatalf("write to a lingering connection: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read from a lingering connection = %v, want its end of stream", err)
	}
	_ = client.Close()
	waitLingering(t, th, 0, time.Second)
}

// TestLingerIsBounded: a lingering connection ends after refusalLinger when
// the client never hangs up, and after refusalDrainLimit bytes when it keeps
// sending; beyond maxLingering a connection is closed outright.
func TestLingerIsBounded(t *testing.T) {
	t.Run("time", func(t *testing.T) {
		th := newTestThrottle()
		a, _ := lingerPair(t, th)
		a.linger()
		waitLingering(t, th, 1, time.Second)
		waitLingering(t, th, 0, refusalLinger+2*time.Second)
	})
	t.Run("bytes", func(t *testing.T) {
		th := newTestThrottle()
		a, client := lingerPair(t, th)
		a.linger()
		waitLingering(t, th, 1, time.Second)
		buf := make([]byte, refusalDrainLimit+1)
		go func() { _, _ = client.Write(buf) }()
		waitLingering(t, th, 0, refusalLinger/2)
	})
	t.Run("count", func(t *testing.T) {
		th := newTestThrottle()
		th.lingering.Store(maxLingering)
		a, client := lingerPair(t, th)
		defer th.lingering.Store(0)
		a.linger()
		if a.lingered.Load() {
			t.Fatal("a connection lingers beyond maxLingering")
		}
		if got := th.lingering.Load(); got != maxLingering {
			t.Fatalf("lingering = %d after a refused linger, want %d", got, maxLingering)
		}
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("read from a connection closed outright = %v", err)
		}
	})
}

// TestStopEndsLingeringConnections: stopping the throttle (Server.Shutdown)
// closes the connections lingering then and refuses new lingers.
func TestStopEndsLingeringConnections(t *testing.T) {
	th := newTestThrottle()
	a, client := lingerPair(t, th)
	a.linger()
	waitLingering(t, th, 1, time.Second)
	th.stop()
	waitLingering(t, th, 0, time.Second)
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read from a connection ended by stop = %v", err)
	}
	b, _ := lingerPair(t, th)
	b.linger()
	if b.lingered.Load() {
		t.Fatal("a connection lingers after stop")
	}
}
