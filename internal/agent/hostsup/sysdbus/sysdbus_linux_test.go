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

package sysdbus

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeSystemd is a peer-to-peer D-Bus server that answers like systemd's
// manager and records every method it receives.
type fakeSystemd struct {
	t       *testing.T
	ln      *net.UnixListener
	path    string
	mu      sync.Mutex
	methods []string
	serial  uint32
	// reply answers a method call with a body or an error name.
	reply func(member string, body []any) (out []any, errName string)
	// after runs after a reply is written, to emit signals.
	after func(member string, emit func(*dbus.Message))
}

func newFakeSystemd(t *testing.T) *fakeSystemd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSystemd{t: t, ln: ln, path: path}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

func (f *fakeSystemd) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}

func (f *fakeSystemd) serve() {
	for {
		c, err := f.ln.AcceptUnix()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

// sasl runs the server side of the authentication.
func sasl(r *bufio.Reader, w net.Conn) error {
	nul, err := r.ReadByte()
	if err != nil || nul != 0 {
		return errors.New("no leading NUL")
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		var resp string
		switch {
		case line == "AUTH":
			resp = "REJECTED EXTERNAL"
		case strings.HasPrefix(line, "AUTH EXTERNAL"):
			resp = "OK 0123456789abcdef0123456789abcdef"
		case line == "NEGOTIATE_UNIX_FD":
			resp = "AGREE_UNIX_FD"
		case line == "BEGIN":
			return nil
		default:
			resp = "ERROR"
		}
		if _, err := w.Write([]byte(resp + "\r\n")); err != nil {
			return err
		}
	}
}

func (f *fakeSystemd) send(w net.Conn, m *dbus.Message) {
	var buf bytes.Buffer
	if err := m.EncodeTo(&buf, binary.LittleEndian); err != nil {
		f.t.Errorf("encode: %v", err)
		return
	}
	b := buf.Bytes()
	f.mu.Lock()
	f.serial++
	binary.LittleEndian.PutUint32(b[8:12], f.serial)
	f.mu.Unlock()
	_, _ = w.Write(b)
}

func (f *fakeSystemd) handle(c *net.UnixConn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	if err := sasl(r, c); err != nil {
		return
	}
	for {
		m, err := dbus.DecodeMessage(r)
		if err != nil {
			return
		}
		if m.Type != dbus.TypeMethodCall {
			continue
		}
		iface, _ := m.Headers[dbus.FieldInterface].Value().(string)
		member, _ := m.Headers[dbus.FieldMember].Value().(string)
		name := iface + "." + member
		f.mu.Lock()
		f.methods = append(f.methods, name)
		f.mu.Unlock()
		out, errName := f.reply(name, m.Body)
		if errName != "" {
			f.send(c, &dbus.Message{Type: dbus.TypeError, Headers: map[dbus.HeaderField]dbus.Variant{
				dbus.FieldReplySerial: dbus.MakeVariant(m.Serial()),
				dbus.FieldErrorName:   dbus.MakeVariant(errName),
				dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf("")),
			}, Body: []any{"refused by the fake"}})
		} else {
			h := map[dbus.HeaderField]dbus.Variant{dbus.FieldReplySerial: dbus.MakeVariant(m.Serial())}
			if len(out) > 0 {
				h[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(out...))
			}
			f.send(c, &dbus.Message{Type: dbus.TypeMethodReply, Headers: h, Body: out})
		}
		if f.after != nil {
			f.after(name, func(s *dbus.Message) { f.send(c, s) })
		}
	}
}

// jobRemoved is a JobRemoved signal.
func jobRemoved(id uint32, job, unit, result string) *dbus.Message {
	body := []any{id, dbus.ObjectPath(job), unit, result}
	return &dbus.Message{Type: dbus.TypeSignal, Headers: map[dbus.HeaderField]dbus.Variant{
		dbus.FieldPath:      dbus.MakeVariant(dbus.ObjectPath(ManagerPath)),
		dbus.FieldInterface: dbus.MakeVariant("org.freedesktop.systemd1.Manager"),
		dbus.FieldMember:    dbus.MakeVariant("JobRemoved"),
		dbus.FieldSignature: dbus.MakeVariant(dbus.SignatureOf(body...)),
	}, Body: body}
}

const testJob = "/org/freedesktop/systemd1/job/42"

// standardReply answers every allowed method.
func standardReply(member string, _ []any) ([]any, string) {
	switch member {
	case MethodStartTransientUnit:
		return []any{dbus.ObjectPath(testJob)}, ""
	case MethodGetUnit:
		return []any{dbus.ObjectPath("/org/freedesktop/systemd1/unit/vrtg_2dvms_2escope")}, ""
	case MethodSubscribe, MethodUnsubscribe:
		return nil, ""
	case MethodGet:
		return []any{dbus.MakeVariant("active")}, ""
	case MethodGetAll:
		return []any{map[string]dbus.Variant{"Slice": dbus.MakeVariant("vrtg.slice"), "Delegate": dbus.MakeVariant(true)}}, ""
	}
	return nil, "org.freedesktop.DBus.Error.UnknownMethod"
}

func dial(t *testing.T, f *fakeSystemd) Manager {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m, err := Dial(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestMethodsExact: the client's method list is exactly the enumerated
// systemd methods.
func TestMethodsExact(t *testing.T) {
	want := []string{
		"org.freedesktop.systemd1.Manager.StartTransientUnit", "org.freedesktop.systemd1.Manager.GetUnit",
		"org.freedesktop.systemd1.Manager.Subscribe", "org.freedesktop.systemd1.Manager.Unsubscribe",
		"org.freedesktop.DBus.Properties.Get", "org.freedesktop.DBus.Properties.GetAll",
	}
	got := Methods()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Methods = %v, want %v", got, want)
	}
}

// TestClientSendsOnlyListedMethods drives every Manager method against the
// fake and checks that what reached it is exactly the method list.
func TestClientSendsOnlyListedMethods(t *testing.T) {
	f := newFakeSystemd(t)
	f.reply = standardReply
	f.after = func(member string, emit func(*dbus.Message)) {
		if member == MethodStartTransientUnit {
			emit(jobRemoved(41, "/org/freedesktop/systemd1/job/41", "other.service", "failed"))
			emit(jobRemoved(42, testJob, "vrtg-vms.scope", "done"))
		}
	}
	m := dial(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := m.StartTransientUnit(ctx, "vrtg-vms.scope", "fail", []Property{
		{Name: "Slice", Value: StringValue("vrtg.slice")}, {Name: "Delegate", Value: BoolValue(true)},
		{Name: "DelegateControllers", Value: StringsValue([]string{"cpu", "memory", "pids"})},
		{Name: "PIDs", Value: PIDsValue([]uint32{1})}, {Name: "TimeoutStopUSec", Value: Uint64Value(1)},
	})
	if err != nil || job != testJob {
		t.Fatalf("StartTransientUnit = %q, %v", job, err)
	}
	if res, err := m.WaitJob(ctx, job); err != nil || res != "done" {
		t.Errorf("WaitJob = %q, %v (the unrelated job must be skipped)", res, err)
	}
	p, err := m.GetUnit(ctx, "vrtg-vms.scope")
	if err != nil {
		t.Fatal(err)
	}
	all, err := m.GetAll(ctx, p, InterfaceScope)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := all["Slice"].String(); s != "vrtg.slice" {
		t.Errorf("GetAll Slice = %q", s)
	}
	if b, _ := all["Delegate"].Bool(); !b {
		t.Error("GetAll Delegate")
	}
	v, err := m.Get(ctx, p, InterfaceUnit, "ActiveState")
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := v.String(); s != "active" {
		t.Errorf("Get = %q", s)
	}
	if err := m.Unsubscribe(ctx); err != nil {
		t.Fatal(err)
	}
	got := f.received()
	slices.Sort(got)
	got = slices.Compact(got)
	want := Methods()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("methods received %v, want %v", got, want)
	}
}

// TestCallRefusesUnlistedMethod: the one sending function refuses a method
// outside the list before anything is sent.
func TestCallRefusesUnlistedMethod(t *testing.T) {
	f := newFakeSystemd(t)
	f.reply = func(string, []any) ([]any, string) { return nil, "" }
	m, ok := dial(t, f).(*conn)
	if !ok {
		t.Fatal("Dial did not return the peer-to-peer connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, method := range []string{"org.freedesktop.systemd1.Manager.StopUnit", "org.freedesktop.systemd1.Manager.StartUnit",
		"org.freedesktop.DBus.Properties.Set", "org.freedesktop.systemd1.Manager.KillUnit"} {
		if err := m.call(ctx, ManagerPath, method, "vrtg-vms.scope", "replace").Err; !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", method, err)
		}
	}
	// A listed method still goes through, after the refusals.
	if err := m.Subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.received(); len(got) != 1 || got[0] != MethodSubscribe {
		t.Errorf("the fake received %v", got)
	}
}

// TestNoGenericCall: in the package's own source, the only D-Bus send is
// in conn.call, and every caller of conn.call names a Method constant.
func TestNoGenericCall(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "sysdbus_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	sends := map[string]bool{"Call": true, "CallWithContext": true, "Go": true, "GoWithContext": true, "Send": true,
		"SendWithContext": true, "AddMatchSignal": true, "BusObject": true, "Hello": true, "Emit": true, "Export": true}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ce.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sends[sel.Sel.Name] && fn.Name.Name != "call" {
				t.Errorf("%s sends with %s outside call", fn.Name.Name, sel.Sel.Name)
			}
			if sel.Sel.Name == "call" {
				if len(ce.Args) < 3 {
					t.Errorf("%s: call with %d arguments", fn.Name.Name, len(ce.Args))
					return true
				}
				id, ok := ce.Args[2].(*ast.Ident)
				if !ok || !strings.HasPrefix(id.Name, "Method") {
					t.Errorf("%s: call does not name a Method constant", fn.Name.Name)
				}
			}
			return true
		})
	}
}

// TestErrorNames: an error reply is reported by its name.
func TestErrorNames(t *testing.T) {
	f := newFakeSystemd(t)
	f.reply = func(member string, _ []any) ([]any, string) {
		switch member {
		case MethodGetUnit:
			return nil, ErrNoSuchUnit
		case MethodStartTransientUnit:
			return nil, ErrInvalidArgs
		}
		return nil, ""
	}
	m := dial(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := m.GetUnit(ctx, "vrtg-vms.scope")
	if ErrorName(err) != ErrNoSuchUnit {
		t.Errorf("GetUnit: %v (name %q)", err, ErrorName(err))
	}
	_, err = m.StartTransientUnit(ctx, "x.scope", "fail", nil)
	if ErrorName(err) != ErrInvalidArgs {
		t.Errorf("StartTransientUnit: %v", err)
	}
	if ErrorName(errors.New("plain")) != "" {
		t.Error("a plain error has a name")
	}
}

// TestWaitJobBounded: the wait ends with the context.
func TestWaitJobBounded(t *testing.T) {
	f := newFakeSystemd(t)
	f.reply = standardReply
	m := dial(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := m.WaitJob(ctx, testJob); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitJob: %v", err)
	}
}

// TestValues: the property value constructors carry the D-Bus types systemd
// expects.
func TestValues(t *testing.T) {
	for v, want := range map[*Value]string{
		ptr(StringValue("x")): "s", ptr(BoolValue(true)): "b", ptr(StringsValue([]string{"a"})): "as",
		ptr(Uint64Value(1)): "t", ptr(PIDsValue([]uint32{1})): "au", ptr(PIDFDsValue([]int{3})): "ah",
	} {
		if v.Signature() != want {
			t.Errorf("signature %q, want %q", v.Signature(), want)
		}
	}
}

func ptr(v Value) *Value { return &v }
