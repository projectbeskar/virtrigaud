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

// Package sysdbus is the scope helper's D-Bus client of systemd
// (development builds only). Only the scope role uses it; the other roles'
// units hide /run, so they cannot reach systemd at all.
//
// It talks peer to peer to systemd's private socket (/run/systemd/private):
// no message bus, no name ownership, no Hello. The client can send exactly
// the methods of Methods and nothing else: there is no generic call. It
// decides on D-Bus error names, never on message text.
package sysdbus

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/godbus/dbus/v5"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// PrivateSocket is systemd's private socket.
const PrivateSocket = "/run/systemd/private"

// systemd's object names.
const (
	// Destination is systemd's bus name.
	Destination = "org.freedesktop.systemd1"
	// ManagerPath is the manager object.
	ManagerPath = "/org/freedesktop/systemd1"
	// InterfaceUnit is the unit interface of a unit object.
	InterfaceUnit = "org.freedesktop.systemd1.Unit"
	// InterfaceScope is the scope interface of a scope unit object.
	InterfaceScope = "org.freedesktop.systemd1.Scope"
)

// The only methods the client sends.
const (
	// MethodStartTransientUnit creates a transient unit.
	MethodStartTransientUnit = "org.freedesktop.systemd1.Manager.StartTransientUnit"
	// MethodGetUnit returns a loaded unit's object path.
	MethodGetUnit = "org.freedesktop.systemd1.Manager.GetUnit"
	// MethodSubscribe asks for the manager's signals on this connection.
	MethodSubscribe = "org.freedesktop.systemd1.Manager.Subscribe"
	// MethodUnsubscribe stops them.
	MethodUnsubscribe = "org.freedesktop.systemd1.Manager.Unsubscribe"
	// MethodGet reads one property.
	MethodGet = "org.freedesktop.DBus.Properties.Get"
	// MethodGetAll reads every property of an interface.
	MethodGetAll = "org.freedesktop.DBus.Properties.GetAll"
)

// SignalJobRemoved is the one signal the client reads.
const SignalJobRemoved = "org.freedesktop.systemd1.Manager.JobRemoved"

// Methods lists every method the client can send.
func Methods() []string {
	return []string{MethodStartTransientUnit, MethodGetUnit, MethodSubscribe, MethodUnsubscribe, MethodGet, MethodGetAll}
}

// The D-Bus error names the helper decides on.
const (
	// ErrNoSuchUnit: no unit of that name is loaded.
	ErrNoSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"
	// ErrUnitExists: a unit of that name already exists.
	ErrUnitExists = "org.freedesktop.systemd1.UnitExists"
	// ErrInvalidArgs: systemd refused an argument (an unknown or invalid
	// property among them).
	ErrInvalidArgs = "org.freedesktop.DBus.Error.InvalidArgs"
	// ErrPropertyReadOnly: the property cannot be set.
	ErrPropertyReadOnly = "org.freedesktop.DBus.Error.PropertyReadOnly"
	// ErrUnknownProperty: the property does not exist.
	ErrUnknownProperty = "org.freedesktop.DBus.Error.UnknownProperty"
)

// ErrNotAllowed is returned for a method outside Methods.
var ErrNotAllowed = errors.New("D-Bus method not allowed")

// Error is a D-Bus error reply.
type Error struct {
	// Name is the error name.
	Name string
	// Message is the first string of the body, for logs only.
	Message string
}

// Error implements error.
func (e *Error) Error() string { return fmt.Sprintf("systemd: %s: %s", e.Name, e.Message) }

// ErrorName returns the D-Bus error name in err's chain, or "".
func ErrorName(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Name
	}
	return ""
}

// Property is one unit property for StartTransientUnit.
type Property struct {
	// Name is the property's name.
	Name string
	// Value is its D-Bus value.
	Value Value
}

// Value is a D-Bus value of one of the types a scope property uses.
type Value struct {
	v dbus.Variant
}

// StringValue is a string ("s").
func StringValue(s string) Value { return Value{dbus.MakeVariant(s)} }

// BoolValue is a boolean ("b").
func BoolValue(b bool) Value { return Value{dbus.MakeVariant(b)} }

// StringsValue is a string list ("as").
func StringsValue(s []string) Value { return Value{dbus.MakeVariant(append([]string{}, s...))} }

// Uint64Value is an unsigned 64-bit integer ("t").
func Uint64Value(u uint64) Value { return Value{dbus.MakeVariant(u)} }

// PIDsValue is a pid list ("au").
func PIDsValue(pids []uint32) Value { return Value{dbus.MakeVariant(append([]uint32{}, pids...))} }

// PIDFDsValue is a pidfd list ("ah"), passed as file descriptors.
func PIDFDsValue(fds []int) Value {
	out := make([]dbus.UnixFD, len(fds))
	for i, fd := range fds {
		out[i] = dbus.UnixFD(fd) // #nosec G115 -- a descriptor number fits in int32
	}
	return Value{dbus.MakeVariant(out)}
}

// DeviceAllowEntry is one device access rule of a unit (DeviceAllow=): a
// device node and its rights ("r", "w", "m").
type DeviceAllowEntry struct {
	Path, Rights string
}

// DeviceAllowValue is a device access list ("a(ss)").
func DeviceAllowValue(e []DeviceAllowEntry) Value {
	return Value{dbus.MakeVariant(append([]DeviceAllowEntry{}, e...))}
}

// DeviceAllow returns a device access list value, as built or as systemd
// sends it back (an array of two-string structures).
func (v Value) DeviceAllow() ([]DeviceAllowEntry, bool) {
	switch x := v.v.Value().(type) {
	case []DeviceAllowEntry:
		return append([]DeviceAllowEntry{}, x...), true
	case [][]any:
		out := make([]DeviceAllowEntry, 0, len(x))
		for _, f := range x {
			if len(f) != 2 {
				return nil, false
			}
			p, ok1 := f[0].(string)
			r, ok2 := f[1].(string)
			if !ok1 || !ok2 {
				return nil, false
			}
			out = append(out, DeviceAllowEntry{Path: p, Rights: r})
		}
		return out, true
	}
	return nil, false
}

// Signature is the value's D-Bus signature.
func (v Value) Signature() string { return v.v.Signature().String() }

// String returns a string value.
func (v Value) String() (string, bool) { s, ok := v.v.Value().(string); return s, ok }

// Bool returns a boolean value.
func (v Value) Bool() (bool, bool) { b, ok := v.v.Value().(bool); return b, ok }

// Strings returns a string list value.
func (v Value) Strings() ([]string, bool) { s, ok := v.v.Value().([]string); return s, ok }

// Uint64 returns an unsigned 64-bit value.
func (v Value) Uint64() (uint64, bool) { u, ok := v.v.Value().(uint64); return u, ok }

// Manager is systemd's manager, as the scope role uses it.
type Manager interface {
	// StartTransientUnit creates a transient unit and returns its job's
	// object path.
	StartTransientUnit(ctx context.Context, name, mode string, props []Property) (string, error)
	// GetUnit returns a loaded unit's object path; an *Error named
	// ErrNoSuchUnit when none is loaded.
	GetUnit(ctx context.Context, name string) (string, error)
	// Subscribe asks for the manager's signals.
	Subscribe(ctx context.Context) error
	// Unsubscribe stops them.
	Unsubscribe(ctx context.Context) error
	// WaitJob waits, bounded by ctx, for the JobRemoved signal of job and
	// returns its result ("done", "failed", ...). Subscribe first.
	WaitJob(ctx context.Context, job string) (string, error)
	// GetAll reads every property of iface on the object path.
	GetAll(ctx context.Context, path, iface string) (map[string]Value, error)
	// Get reads one property.
	Get(ctx context.Context, path, iface, name string) (Value, error)
	// Close closes the connection.
	Close() error
}

// conn is a Manager over a peer-to-peer connection.
type conn struct {
	c   *dbus.Conn
	sig chan *dbus.Signal
}

// signalBuffer bounds the signals buffered while a job runs.
const signalBuffer = 256

// Dial connects to systemd's private socket at path and authenticates with
// the process's uid. The connection closes when ctx ends or at Close.
func Dial(ctx context.Context, path string) (Manager, error) {
	c, err := dbus.Dial("unix:path="+path, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to systemd at %s: %w", path, err)
	}
	if err := c.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(os.Geteuid()))}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("authenticate to systemd at %s: %w", path, err)
	}
	sig := make(chan *dbus.Signal, signalBuffer)
	c.Signal(sig)
	return &conn{c: c, sig: sig}, nil
}

// call sends one allowed method. It is the only place a method is sent.
func (m *conn) call(ctx context.Context, path, method string, args ...any) *dbus.Call {
	if !slices.Contains(Methods(), method) && !guard.Off(guard.ScopeDBusMethods) {
		return &dbus.Call{Err: fmt.Errorf("%w: %s", ErrNotAllowed, method)}
	}
	return m.c.Object(Destination, dbus.ObjectPath(path)).CallWithContext(ctx, method, 0, args...)
}

// wrap turns a D-Bus error reply into an *Error.
func wrap(what string, err error) error {
	var de dbus.Error
	if errors.As(err, &de) {
		e := &Error{Name: de.Name}
		if len(de.Body) > 0 {
			if s, ok := de.Body[0].(string); ok {
				e.Message = s
			}
		}
		return fmt.Errorf("%s: %w", what, e)
	}
	var dep *dbus.Error
	if errors.As(err, &dep) && dep != nil {
		return wrap(what, *dep)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// unitProperty is the D-Bus struct of one property, (sv).
type unitProperty struct {
	Name  string
	Value dbus.Variant
}

// auxUnit is the D-Bus struct of an auxiliary unit, (sa(sv)); none is sent.
type auxUnit struct {
	Name  string
	Props []unitProperty
}

func (m *conn) StartTransientUnit(ctx context.Context, name, mode string, props []Property) (string, error) {
	ps := make([]unitProperty, len(props))
	for i, p := range props {
		ps[i] = unitProperty{Name: p.Name, Value: p.Value.v}
	}
	var job dbus.ObjectPath
	if err := m.call(ctx, ManagerPath, MethodStartTransientUnit, name, mode, ps, []auxUnit{}).Store(&job); err != nil {
		return "", wrap("start transient unit "+name, err)
	}
	return string(job), nil
}

func (m *conn) GetUnit(ctx context.Context, name string) (string, error) {
	var p dbus.ObjectPath
	if err := m.call(ctx, ManagerPath, MethodGetUnit, name).Store(&p); err != nil {
		return "", wrap("get unit "+name, err)
	}
	return string(p), nil
}

func (m *conn) Subscribe(ctx context.Context) error {
	if err := m.call(ctx, ManagerPath, MethodSubscribe).Err; err != nil {
		return wrap("subscribe", err)
	}
	return nil
}

func (m *conn) Unsubscribe(ctx context.Context) error {
	if err := m.call(ctx, ManagerPath, MethodUnsubscribe).Err; err != nil {
		return wrap("unsubscribe", err)
	}
	return nil
}

func (m *conn) WaitJob(ctx context.Context, job string) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("wait for job %s: %w", job, ctx.Err())
		case s, ok := <-m.sig:
			if !ok {
				return "", fmt.Errorf("wait for job %s: the connection closed", job)
			}
			if s.Name != SignalJobRemoved || len(s.Body) != 4 {
				continue
			}
			p, ok1 := s.Body[1].(dbus.ObjectPath)
			result, ok2 := s.Body[3].(string)
			if ok1 && ok2 && string(p) == job {
				return result, nil
			}
		}
	}
}

func (m *conn) GetAll(ctx context.Context, path, iface string) (map[string]Value, error) {
	var raw map[string]dbus.Variant
	if err := m.call(ctx, path, MethodGetAll, iface).Store(&raw); err != nil {
		return nil, wrap("read the properties of "+path, err)
	}
	out := make(map[string]Value, len(raw))
	for k, v := range raw {
		out[k] = Value{v}
	}
	return out, nil
}

func (m *conn) Get(ctx context.Context, path, iface, name string) (Value, error) {
	var v dbus.Variant
	if err := m.call(ctx, path, MethodGet, iface, name).Store(&v); err != nil {
		return Value{}, wrap("read property "+name+" of "+path, err)
	}
	return Value{v}, nil
}

func (m *conn) Close() error { return m.c.Close() }

// NewValue wraps a Go value as a D-Bus value, for fakes in tests.
func NewValue(v any) Value { return Value{dbus.MakeVariant(v)} }

// Raw returns the Go value inside, for fakes in tests.
func (v Value) Raw() any { return v.v.Value() }
