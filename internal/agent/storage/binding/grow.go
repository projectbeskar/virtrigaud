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

package binding

import (
	"context"
	"errors"
)

// errGrowLater is the cause of the grow methods' refusal: disk grow (the
// offline grow, the record of an online grow and the READY rewrite) is part
// of the frozen API and comes in a later change.
var errGrowLater = errors.New("disk grow is not implemented yet")

// GrowOffline grows a stopped VM's root disk to target bytes (never a
// shrink), under positive no-VMM evidence and a pin. Not implemented yet: it
// does nothing, records nothing, and returns a definite failure (wraps
// executor.ErrNotPerformed) with ReasonNotImplemented.
func (m *Manager) GrowOffline(_ context.Context, _ StepRef, _ string, _ []byte, _ uint64) error {
	return notPerformed(ReasonNotImplemented, errGrowLater)
}

// RecordOnlineGrow records a grow the VMM made while the VM ran (the size
// made durable, the READY rewrite). Not implemented yet: it does nothing,
// records nothing, and returns a definite failure with ReasonNotImplemented.
func (m *Manager) RecordOnlineGrow(_ context.Context, _ StepRef, _ string, _ []byte, _ uint64) error {
	return notPerformed(ReasonNotImplemented, errGrowLater)
}

// GrowGoal answers Goal for a grow step. Not implemented yet: since neither
// grow method ever does anything, it can only answer unknown (an error),
// never false.
func (m *Manager) GrowGoal(_ context.Context, _ StepRef, _ string, _ []byte, _ uint64) (bool, error) {
	return false, inDoubt(ReasonNotImplemented, errGrowLater)
}
