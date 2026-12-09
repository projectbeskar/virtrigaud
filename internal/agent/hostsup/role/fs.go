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

package role

import (
	"time"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// StateChangingRoleRate caps the state-changing requests of all of a
// role's verbs together, on top of each verb's StateChangingRate: every
// such request that reaches its handler writes an audit record that is
// never suppressed, so the role's total, not only each verb's, must stay
// low enough that a flood cannot rotate the audit trail out of the journal.
// The burst is above one verb's burst, so a burst of one verb does not
// starve another.
var StateChangingRoleRate = Rate{PerSec: 50, Burst: 200}

// FSIdleExit is how long the fs role stays up with no connection open
// before it exits; socket activation starts it again on the next request.
// The pools' writable paths are bound into a helper's mount namespace when
// it starts, so a fresh start is what picks up a pool mounted (or mounted
// again) since: an idle exit keeps that view at most this stale without
// tying the one helper to any single pool's mount unit. A minute outlasts
// the few requests of one storage operation, and keeps the starts it adds
// to at most five per five minutes, well inside the unit's start limit.
const FSIdleExit = 60 * time.Second

// FSMaxLifetime bounds how long one fs role process serves: once it is
// older, it exits as soon as no connection is open, even when steady
// requests about other pools never let it reach FSIdleExit. That bounds how
// stale its view of the pools' mounts can get (a pool mounted outside its
// mount unit after the start is refused with pool_identity until the next
// start) without coupling the helper to any pool's mount unit. It adds at
// most one start per ten minutes to the unit's start limit.
//
// The lifetime exit, like the idle exit, happens only at a moment no
// connection is open: a client that kept a connection open would keep the
// helper up. The agent's client opens one connection per request and closes
// it when the answer arrives (or the request's deadline passes), so it never
// holds one for longer than a request.
const FSMaxLifetime = 10 * time.Minute

// MaxLifetime returns how long one process of role r may serve before it
// exits at its next idle moment; 0 means no bound. Only the fs role has one,
// for the reason IdleExit gives.
func MaxLifetime(r Role) time.Duration {
	if r == FS {
		return FSMaxLifetime
	}
	return 0
}

// IdleExit returns how long role r may stay idle before it exits; 0 means
// never. Only the fs role exits when idle: the scope role holds the VM
// scope anchor's lifeline, whose end would end the anchor and the scope,
// and the vmm role is the parent of the workloads it spawned and keeps
// their exit status.
func IdleExit(r Role) time.Duration {
	if r == FS {
		return FSIdleExit
	}
	return 0
}

// The reasons of the filesystem verbs.
const (
	// ReasonGrammar: a request field is outside its grammar (an unknown
	// pool, a path the verb does not accept, a target kind or label type
	// that does not fit).
	ReasonGrammar = "grammar"
	// ReasonPoolIdentity: the filesystem under a pool's mount point, or the
	// pool's marker, is not the configured one.
	ReasonPoolIdentity = "pool_identity"
	// ReasonProject: the target directory carries another project id.
	ReasonProject = "project"
	// ReasonUnconfigured: the helper configuration lacks what the verb
	// needs (a pool's identity, the project id range, the label map).
	ReasonUnconfigured = "unconfigured"
	// ReasonLabelReadback: a label read back after setting it is not the
	// requested one.
	ReasonLabelReadback = "label_readback"
	// ReasonBelowUsage: a new hard limit would lower a project's limit
	// below what the project already uses.
	ReasonBelowUsage = "below_usage"
	// ReasonQuotaNotEnforced: the pool's mount does not enforce project
	// quotas (none, or pqnoenforce), so a limit would bound nothing.
	ReasonQuotaNotEnforced = "quota_not_enforced"
)

// fsReasons extends the closed reason sets with the filesystem verbs'.
var fsReasons = map[pb.Status][]string{
	pb.Status_BAD_REQUEST:      {ReasonGrammar},
	pb.Status_TARGET_MISMATCH:  {ReasonPoolIdentity, ReasonProject},
	pb.Status_UNSUPPORTED_HOST: {ReasonUnconfigured, ReasonQuotaNotEnforced},
	pb.Status_INTERNAL:         {ReasonLabelReadback},
	pb.Status_OUT_OF_RANGE:     {ReasonBelowUsage},
}

func init() {
	for s, rs := range fsReasons {
		reasons[s] = append(reasons[s], rs...)
	}
}
