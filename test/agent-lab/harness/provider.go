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
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/projectbeskar/virtrigaud/internal/agent/attest/attesttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	agentv1 "github.com/projectbeskar/virtrigaud/proto/rpc/agent/v1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/agent-lab/internal/labpki"
)

// Agent states as the harness reports them (the AgentState of a verified
// answer, without its prefix).
const (
	// StateReady is a ready agent.
	StateReady = "READY"
	// StateUnattested is an agent that refuses operations, awaiting its
	// attestation among other causes.
	StateUnattested = "UNATTESTED"
	// StateQuarantined is an agent whose store is quarantined.
	StateQuarantined = "QUARANTINED"
)

// Attestation outcomes as the harness reports them (the AuthorityOutcome of
// a verified authority answer without its prefix, or NOT_ISSUED when the
// agent issued no challenge).
const (
	// OutcomeApplied is an applied attestation.
	OutcomeApplied = "APPLIED"
	// OutcomeAlreadyApplied is an attestation the agent had applied before.
	OutcomeAlreadyApplied = "ALREADY_APPLIED"
	// OutcomeRefused is an attestation the agent refused.
	OutcomeRefused = "REFUSED"
	// OutcomeQuarantined is an attestation that quarantined the store.
	OutcomeQuarantined = "QUARANTINED"
	// OutcomeNotApplicable is an attestation the agent found not
	// applicable.
	OutcomeNotApplicable = "NOT_APPLICABLE"
	// OutcomeNotIssued is a challenge the agent did not issue; Reason
	// carries its not-issued reason.
	OutcomeNotIssued = "NOT_ISSUED"
)

// apiVersion is the caller API version the harness Provider sends in Hello.
const apiVersion = 1

// nonceSize is the size of an answer nonce.
const nonceSize = 16

// ProviderOptions configures NewProvider.
type ProviderOptions struct {
	// Grants signs the attestation grants; nil signs them under the
	// fixture's grant anchor. A signer under another anchor is what a
	// forged authority would hold: tests use it to show that the agent
	// refuses it.
	Grants *attesttest.Signer
	// Now is the Provider's clock for answer verification; nil uses
	// time.Now.
	Now func() time.Time
}

// Provider is the harness Provider: it dials the agent as the fixture's lab
// Provider, verifies every signed answer as the manager does, and attests
// the agent as the manager's host ledger does.
type Provider struct {
	f       *Fixture
	grants  *attesttest.Signer
	anchors *x509.CertPool
	pins    []string
	now     func() time.Time
}

// NewProvider returns the harness Provider of f.
func NewProvider(f *Fixture, o ProviderOptions) (*Provider, error) {
	p := &Provider{f: f, grants: o.Grants, now: o.Now}
	if p.now == nil {
		p.now = time.Now
	}
	if p.grants == nil {
		anchor, key, err := labpki.LoadGrantAnchor(f.IdentityDir())
		if err != nil {
			return nil, fmt.Errorf("harness Provider: %w", err)
		}
		if p.grants, err = attesttest.NewSigner(anchor, key); err != nil {
			return nil, fmt.Errorf("harness Provider: %w", err)
		}
	}
	var err error
	if p.anchors, err = labpki.LoadHostCAPool(f.IdentityDir()); err != nil {
		return nil, fmt.Errorf("harness Provider: %w", err)
	}
	// The pin of the host key, as the manager pins a Host's agent key.
	key, err := labpki.LoadHostKey(f.IdentityDir())
	if err != nil {
		return nil, fmt.Errorf("harness Provider: %w", err)
	}
	pin, err := hostidentity.SPKIPin(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("harness Provider: pin the host key: %w", err)
	}
	p.pins = []string{pin}
	return p, nil
}

// Dial connects to the agent at addr as the lab Provider.
func (p *Provider) Dial(addr string) (*grpc.ClientConn, error) {
	return labpki.Dial(p.f.IdentityDir(), addr)
}

// expectation is what the manager expects of one answer of the fixture's
// host to a request that carried nonce.
func (p *Provider) expectation(bodyType string, nonce []byte) hostidentity.AnswerExpectation {
	return hostidentity.AnswerExpectation{
		BodyType: bodyType, Anchors: p.anchors, HostURI: p.f.Manifest.HostURI, HostName: p.f.Record.Host, HostID: p.f.Record.Host,
		Pins: p.pins, ProviderUID: p.f.Record.ProviderUID, InstallID: p.f.Record.InstallID, EnrolmentID: p.f.Record.EnrolmentID,
		Nonce: nonce, Now: p.now(),
	}
}

// Observation is what a verified Hello answer says about the agent.
type Observation struct {
	// State is the agent state (StateReady, StateUnattested,
	// StateQuarantined).
	State string
	// Reason is the answer's state reason ("" when none).
	Reason string
	// Position is the store position the answer signed.
	Position *Position
}

// stateName is s without its prefix.
func stateName(s providerv1.AgentState) string {
	return strings.TrimPrefix(s.String(), "AGENT_STATE_")
}

// newNonce draws an answer nonce.
func newNonce() ([]byte, error) {
	n := make([]byte, nonceSize)
	if _, err := rand.Read(n); err != nil {
		return nil, fmt.Errorf("draw a nonce: %w", err)
	}
	return n, nil
}

// Hello calls Hello on the agent behind cc and verifies its signed answer.
// An unsigned answer, or one that does not verify, is an error: the harness
// observes only what the agent signed for the fixture's host.
func (p *Provider) Hello(ctx context.Context, cc grpc.ClientConnInterface) (Observation, error) {
	n, err := newNonce()
	if err != nil {
		return Observation{}, err
	}
	resp, err := agentv1.NewAgentServiceClient(cc).Hello(ctx, &agentv1.HelloRequest{AnswerNonce: n, CallerApiVersion: apiVersion})
	if err != nil {
		return Observation{}, fmt.Errorf("hello: %w", err)
	}
	va, err := hostidentity.VerifyAnswer(resp.GetHostAnswer(), p.expectation(hostidentity.BodyTypeHostAnswer, n))
	if err != nil {
		return Observation{}, fmt.Errorf("hello: %w", err)
	}
	c := va.Context
	return Observation{State: stateName(c.GetAgentState()), Reason: c.GetStateReason(), Position: positionOf(va.Position)}, nil
}

// AttestOptions configures one attestation.
type AttestOptions struct {
	// Ledger is the ledger position the grant names; nil names the store's
	// own position from the challenge answer (the manager's ledger of a
	// store it has not seen before).
	Ledger *Position
	// EditLedger, when set, changes the ledger position after it was
	// chosen and before the grant is signed. Tests use it to present a
	// position the store does not hold.
	EditLedger func(*providerv1.LedgerPosition)
}

// AttestResult is the outcome of one attestation.
type AttestResult struct {
	// Outcome is the authority answer's outcome (Outcome* constants).
	Outcome string
	// Reason is the outcome reason, or the challenge's not-issued reason.
	Reason string
	// Position is the store position the challenge answer signed.
	Position *Position
}

// outcomeName is o without its prefix.
func outcomeName(o providerv1.AuthorityOutcome) string {
	return strings.TrimPrefix(o.String(), "AUTHORITY_OUTCOME_")
}

// Attest attests the agent behind cc as the manager's host ledger does: a
// Challenge(ATTEST) whose signed answer must verify, then an Attest carrying
// an attestation grant for the challenge's nonce at the ledger position,
// whose signed authority answer must verify against the grant's digest. A
// challenge the agent did not issue is the outcome OutcomeNotIssued; an
// answer that does not verify is an error.
func (p *Provider) Attest(ctx context.Context, cc grpc.ClientConnInterface, o AttestOptions) (AttestResult, error) {
	ha := providerv1.NewHostAuthorityClient(cc)
	n, err := newNonce()
	if err != nil {
		return AttestResult{}, err
	}
	purpose := providerv1.ChallengePurpose_CHALLENGE_PURPOSE_ATTEST
	resp, err := ha.Challenge(ctx, &providerv1.ChallengeRequest{TargetHostId: p.f.Record.Host, AnswerNonce: n, Purpose: purpose})
	if err != nil {
		return AttestResult{}, fmt.Errorf("challenge: %w", err)
	}
	exp := p.expectation(hostidentity.BodyTypeChallengeAnswer, n)
	exp.ChallengePurpose = purpose
	vc, err := hostidentity.VerifyAnswer(resp.GetHostAnswer(), exp)
	if err != nil {
		return AttestResult{}, fmt.Errorf("challenge: %w", err)
	}
	res := AttestResult{Position: positionOf(vc.Position)}
	if r := vc.Challenge.GetNotIssuedReason(); r != "" {
		res.Outcome, res.Reason = OutcomeNotIssued, r
		return res, nil
	}
	ledgerAt := o.Ledger
	if ledgerAt == nil {
		ledgerAt = res.Position
	}
	ledger, err := ledgerAt.ledger()
	if err != nil {
		return AttestResult{}, err
	}
	if o.EditLedger != nil {
		o.EditLedger(ledger)
	}
	t := attesttest.Target{ProviderUID: p.f.Record.ProviderUID, HostID: p.f.Record.Host, InstallID: p.f.Record.InstallID,
		EnrolmentID: p.f.Record.EnrolmentID}
	g, err := p.grants.AttestGrant(t, vc.Challenge.GetChallengeNonce(), ledger)
	if err != nil {
		return AttestResult{}, fmt.Errorf("sign the attestation grant: %w", err)
	}
	if n, err = newNonce(); err != nil {
		return AttestResult{}, err
	}
	ar, err := ha.Attest(ctx, &providerv1.AttestRequest{TargetHostId: p.f.Record.Host, AnswerNonce: n, Grant: g})
	if err != nil {
		return AttestResult{}, fmt.Errorf("attest: %w", err)
	}
	expA := p.expectation(hostidentity.BodyTypeAuthorityAnswer, n)
	expA.GrantKind, expA.GrantDigest = providerv1.GrantKind_GRANT_KIND_ATTEST, grantverify.GrantDigest(g)
	va, err := hostidentity.VerifyAnswer(ar.GetHostAnswer(), expA)
	if err != nil {
		return AttestResult{}, fmt.Errorf("attest: %w", err)
	}
	res.Outcome, res.Reason = outcomeName(va.Authority.GetOutcome()), va.Authority.GetOutcomeReason()
	return res, nil
}

// ServeOptions configures Serve.
type ServeOptions struct {
	// Every is the period at which the agent is asked; zero uses
	// DefaultServeEvery.
	Every time.Duration
	// Ledger is the ledger position of every attestation (nil: the store's
	// own position).
	Ledger *Position
	// Once returns at the first final event: the agent observed ready or
	// quarantined, or an attestation it did not apply.
	Once bool
}

// DefaultServeEvery is Serve's default period.
const DefaultServeEvery = 500 * time.Millisecond

// errUnreachable marks an agent that did not answer.
var errUnreachable = errors.New("the agent did not answer")

// Serve is the harness Provider for an agent it did not start (the real
// vrtg-agent binary on a test host): until ctx ends it asks the agent at
// addr, every o.Every, for a signed Hello; attests it whenever it is
// unattested and issues an attestation challenge; and reports each change
// to emit. With o.Once it returns the first final event. It returns nil when
// ctx ends.
func (p *Provider) Serve(ctx context.Context, addr string, o ServeOptions, emit func(Event)) (Event, error) {
	if o.Every <= 0 {
		o.Every = DefaultServeEvery
	}
	cc, err := p.Dial(addr)
	if err != nil {
		return Event{}, err
	}
	defer func() { _ = cc.Close() }()
	tick := time.NewTicker(o.Every)
	defer tick.Stop()
	var last Event
	report := func(ev Event) {
		if !ev.same(last) {
			last = ev
			emit(ev)
		}
	}
	for {
		ev, final := p.serveOnce(ctx, cc, o)
		if ev.Event != "" {
			report(ev)
		}
		if final && o.Once {
			return ev, nil
		}
		select {
		case <-ctx.Done():
			return last, nil
		case <-tick.C:
		}
	}
}

// serveOnce asks the agent once and attests it when it awaits; final
// reports an event Once returns at.
func (p *Provider) serveOnce(ctx context.Context, cc grpc.ClientConnInterface, o ServeOptions) (Event, bool) {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	obs, err := p.Hello(cctx, cc)
	if err != nil {
		if ctx.Err() != nil {
			return Event{}, false
		}
		return Event{Event: EventUnreachable, Error: fmt.Errorf("%w: %v", errUnreachable, err).Error()}, false
	}
	if obs.State != StateUnattested {
		return obs.event(EventObserved), true
	}
	res, err := p.Attest(cctx, cc, AttestOptions{Ledger: o.Ledger})
	switch {
	case err != nil:
		return Event{Event: EventAttested, State: obs.State, Error: err.Error()}, false
	case res.Outcome == OutcomeNotIssued:
		// Not awaiting an attestation (another cause keeps it unattested):
		// the observation is the event.
		return obs.event(EventObserved), false
	}
	ev := res.event()
	return ev, res.Outcome != OutcomeApplied && res.Outcome != OutcomeAlreadyApplied
}

// callTimeout bounds one call of the harness Provider.
const callTimeout = 30 * time.Second

// event is the Event of an observation.
func (o Observation) event(kind string) Event {
	return Event{Event: kind, State: o.State, Reason: o.Reason, Position: o.Position}
}

// event is the Event of an attestation result.
func (r AttestResult) event() Event {
	return Event{Event: EventAttested, Outcome: r.Outcome, Reason: r.Reason, Position: r.Position}
}
