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
)

// fsReasons extends the closed reason sets with the filesystem verbs'.
var fsReasons = map[pb.Status][]string{
	pb.Status_BAD_REQUEST:      {ReasonGrammar},
	pb.Status_TARGET_MISMATCH:  {ReasonPoolIdentity, ReasonProject},
	pb.Status_UNSUPPORTED_HOST: {ReasonUnconfigured},
	pb.Status_INTERNAL:         {ReasonLabelReadback},
	pb.Status_OUT_OF_RANGE:     {ReasonBelowUsage},
}

func init() {
	for s, rs := range fsReasons {
		reasons[s] = append(reasons[s], rs...)
	}
}
