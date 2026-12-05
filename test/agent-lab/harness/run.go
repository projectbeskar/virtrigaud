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

package harness

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Event kinds.
const (
	// EventAwaiting: the agent awaits its first attestation.
	EventAwaiting = "awaiting"
	// EventAttested: the harness Provider attested the agent; Outcome and
	// Reason say how the agent answered.
	EventAttested = "attested"
	// EventStarted: the agent's start-up sequence ended; State and Reason
	// are those of its signed Hello answer.
	EventStarted = "started"
	// EventRefused: the agent refused to start or stopped during its
	// start-up; Error says why.
	EventRefused = "refused"
	// EventTimeout: the start-up did not end in time.
	EventTimeout = "timeout"
	// EventObserved: a signed Hello answer of an agent the harness did not
	// start (Serve).
	EventObserved = "observed"
	// EventUnreachable: the agent did not answer (Serve).
	EventUnreachable = "unreachable"
	// EventStopped: the agent stopped.
	EventStopped = "stopped"
)

// Event is one line of the harness's report: one JSON object per line on
// the command's standard output.
type Event struct {
	// Event is the kind (Event* constants).
	Event string `json:"event"`
	// State is the agent state of a signed answer (State* constants).
	State string `json:"state,omitempty"`
	// Reason is the state reason of a signed answer or an attestation's
	// outcome reason.
	Reason string `json:"reason,omitempty"`
	// Outcome is an attestation's outcome (Outcome* constants).
	Outcome string `json:"outcome,omitempty"`
	// Position is the store position the agent signed.
	Position *Position `json:"position,omitempty"`
	// Error is the failure, when there is one.
	Error string `json:"error,omitempty"`
	// Addr is the agent's listen address (events of an agent the harness
	// started).
	Addr string `json:"addr,omitempty"`
}

// same reports whether e and o say the same thing.
func (e Event) same(o Event) bool {
	if (e.Position == nil) != (o.Position == nil) || e.Position != nil && *e.Position != *o.Position {
		return false
	}
	e.Position, o.Position = nil, nil
	return e == o
}

// DefaultStartTimeout bounds RunToStart's wait for the end of the start-up.
const DefaultStartTimeout = 2 * time.Minute

// RunOptions configures RunToStart.
type RunOptions struct {
	// NoAttest leaves the agent awaiting its attestation: RunToStart
	// returns the awaiting event once the agent awaits.
	NoAttest bool
	// Attest configures the attestation.
	Attest AttestOptions
	// Timeout bounds the wait; zero uses DefaultStartTimeout.
	Timeout time.Duration
	// Emit, when set, receives every event as it happens.
	Emit func(Event)
}

// ErrStartTimeout is returned by RunToStart when the start-up did not end in
// time.
var ErrStartTimeout = errors.New("the agent's start-up did not end in time")

// RunToStart starts the agent (StartAgent with ao) and drives its start-up
// as a manager would: when the agent awaits its first attestation, the
// harness Provider attests it (unless ro.NoAttest); when the start-up ends,
// a signed Hello answer gives the state the agent reached. It returns the
// running agent and the final event: EventStarted with the agent's state,
// EventAttested when the agent did not apply the attestation (it still
// awaits one), EventAwaiting with ro.NoAttest, or EventRefused when the agent
// stopped (a refused start; the agent is then stopped). The caller stops the
// agent. An error is returned, with the agent stopped, when the agent could
// not be started, the harness could not reach it, or the start-up did not
// end within the timeout (ErrStartTimeout).
func RunToStart(ctx context.Context, p *Provider, ao AgentOptions, ro RunOptions) (*Agent, Event, error) {
	if ro.Timeout <= 0 {
		ro.Timeout = DefaultStartTimeout
	}
	a, err := StartAgent(ctx, p.f, ao)
	if err != nil {
		return nil, Event{}, err
	}
	emit := func(ev Event) {
		if ro.Emit != nil {
			ev.Addr = a.Addr()
			ro.Emit(ev)
		}
	}
	fail := func(ev Event, err error) (*Agent, Event, error) {
		_ = a.Stop()
		emit(ev)
		return nil, ev, err
	}
	wait, cancel := context.WithTimeout(ctx, ro.Timeout)
	defer cancel()
	cc, err := p.Dial(a.Addr())
	if err != nil {
		return fail(Event{Event: EventRefused, Error: err.Error()}, err)
	}
	defer func() { _ = cc.Close() }()

	awaiting := a.Awaiting()
	for {
		select {
		case <-awaiting:
			awaiting = nil
			emit(Event{Event: EventAwaiting})
			if ro.NoAttest {
				return a, Event{Event: EventAwaiting, Addr: a.Addr()}, nil
			}
			res, err := p.Attest(wait, cc, ro.Attest)
			if err != nil {
				return fail(Event{Event: EventAttested, Error: err.Error()}, fmt.Errorf("attest the agent: %w", err))
			}
			ev := res.event()
			emit(ev)
			if res.Outcome != OutcomeApplied && res.Outcome != OutcomeQuarantined {
				// Not applied: the agent keeps awaiting an attestation.
				ev.Addr = a.Addr()
				return a, ev, nil
			}
		case <-a.Started():
			obs, err := p.Hello(wait, cc)
			if err != nil {
				return fail(Event{Event: EventStarted, Error: err.Error()}, fmt.Errorf("observe the agent: %w", err))
			}
			ev := obs.event(EventStarted)
			emit(ev)
			ev.Addr = a.Addr()
			return a, ev, nil
		case <-a.Done():
			ev := Event{Event: EventRefused}
			if err := a.Err(); err != nil {
				ev.Error = err.Error()
			}
			emit(ev)
			ev.Addr = a.Addr()
			return a, ev, nil
		case <-wait.Done():
			return fail(Event{Event: EventTimeout, Error: ErrStartTimeout.Error()}, ErrStartTimeout)
		}
	}
}
