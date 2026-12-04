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

package replay

import (
	"fmt"
	"sync"

	"github.com/go-logr/logr"
)

// startedMsg is the agent's log message at the end of its start-up, with
// its trust state and reason (daemon.Run).
const startedMsg = "started"

// startCapture records the state and reason of the agent's "started" log
// line: the agent's own report of how its start-up ended, which a start that
// gives no signed answer (a store whose records cannot be read) still logs.
// The agent runs in this process, so the line is as trustworthy as the
// agent's code; the classification uses it only for that case.
type startCapture struct {
	mu            sync.Mutex
	state, reason string
	seen          bool
}

// status is the captured report as "STATE (reason)", or "".
func (c *startCapture) status() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.seen {
		return ""
	}
	if c.reason == "" {
		return c.state
	}
	return c.state + " (" + c.reason + ")"
}

// report is the state and reason of the "started" line: the agent's own,
// before an answer maps the reason for a caller (a ledger quarantine is
// answered rolled_back to a request that is not ledger-aware).
func (c *startCapture) report() (state, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state, c.reason
}

// logger wraps next: every line still reaches next.
func (c *startCapture) logger(next logr.Logger) logr.Logger {
	sink := next.GetSink()
	return logr.New(&captureSink{c: c, next: sink})
}

// captureSink is a logr.LogSink that inspects Info lines and forwards
// everything to next (which may be nil: a discarding logger).
type captureSink struct {
	c    *startCapture
	next logr.LogSink
	kv   []any
}

var _ logr.LogSink = (*captureSink)(nil)

// Init implements logr.LogSink.
func (s *captureSink) Init(info logr.RuntimeInfo) {
	if s.next != nil {
		s.next.Init(info)
	}
}

// Enabled implements logr.LogSink: Info is always delivered here, so that
// the start-up line is seen even when next discards it.
func (s *captureSink) Enabled(int) bool { return true }

// Info implements logr.LogSink.
func (s *captureSink) Info(level int, msg string, kv ...any) {
	if msg == startedMsg {
		all := append(append([]any(nil), s.kv...), kv...)
		var state, reason string
		for i := 0; i+1 < len(all); i += 2 {
			switch all[i] {
			case "state":
				state = fmt.Sprint(all[i+1])
			case "reason":
				reason = fmt.Sprint(all[i+1])
			}
		}
		if state != "" {
			s.c.mu.Lock()
			s.c.state, s.c.reason, s.c.seen = state, reason, true
			s.c.mu.Unlock()
		}
	}
	if s.next != nil && s.next.Enabled(level) {
		s.next.Info(level, msg, kv...)
	}
}

// Error implements logr.LogSink.
func (s *captureSink) Error(err error, msg string, kv ...any) {
	if s.next != nil {
		s.next.Error(err, msg, kv...)
	}
}

// WithValues implements logr.LogSink.
func (s *captureSink) WithValues(kv ...any) logr.LogSink {
	out := &captureSink{c: s.c, kv: append(append([]any(nil), s.kv...), kv...)}
	if s.next != nil {
		out.next = s.next.WithValues(kv...)
	}
	return out
}

// WithName implements logr.LogSink.
func (s *captureSink) WithName(name string) logr.LogSink {
	out := &captureSink{c: s.c, kv: s.kv}
	if s.next != nil {
		out.next = s.next.WithName(name)
	}
	return out
}
