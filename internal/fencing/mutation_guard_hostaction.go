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

package fencing

// The host action executor's mutation guards.
const (
	// guardHostActionAfterConsumed: a host action record is appended only
	// for a request the log records as consumed.
	guardHostActionAfterConsumed mutationGuard = "fencing-host-action-after-consumed"
	// guardHostActionOnce: a host's first host action record of a request
	// is the one the action follows; no second one is appended.
	guardHostActionOnce mutationGuard = "fencing-host-action-once"
	// guardForceAcquireForgets: a forced acquisition forgets the term's
	// epoch first, so the evaluation reserves a new counter.
	guardForceAcquireForgets mutationGuard = "fencing-force-acquire-forgets"
	// guardHostActionConsumedSpec: a request the log consumed with another
	// spec digest is never executed.
	guardHostActionConsumedSpec mutationGuard = "fencing-host-action-consumed-spec"
	// guardHostActionHostOfProvider: every host a request names is a Host
	// of the target Provider.
	guardHostActionHostOfProvider mutationGuard = "fencing-host-action-host-of-provider"
	// guardHostActionJumpTarget: a jump approval is consumed and issued only
	// while the term's epoch counter is the target counter.
	guardHostActionJumpTarget mutationGuard = "fencing-host-action-jump-target"
	// guardHostActionAPIService: the consumption waits for a settled
	// APIService version and refuses one that changed while it read.
	guardHostActionAPIService mutationGuard = "fencing-host-action-apiservice"
	// guardHostActionDeadline: a host not applied by the request's notAfter
	// fails, so a consumed request always ends.
	guardHostActionDeadline mutationGuard = "fencing-host-action-deadline"
	// guardHostActionFenceEpoch: a fenced host is applied only once it
	// activated the fence's epoch or a later one.
	guardHostActionFenceEpoch mutationGuard = "fencing-host-action-fence-epoch"
	// guardFenceFloorCarried: a checkpoint carries every fence floor forward.
	guardFenceFloorCarried mutationGuard = "fencing-fence-floor-carried"
	// guardFenceOnce: a fence whose counter floor the term's epoch already
	// reaches is not acquired again.
	guardFenceOnce mutationGuard = "fencing-fence-once"
	// guardFenceFloorBeforeAcquire: a fence's counter floor is recorded
	// before its forced acquisition.
	guardFenceFloorBeforeAcquire mutationGuard = "fencing-fence-floor-before-acquire"
	// guardHostActionsCarried: a checkpoint carries the per-host records of
	// every request not finished.
	guardHostActionsCarried mutationGuard = "fencing-host-actions-carried"
	// guardHostActionsPruned: a checkpoint drops a finished request's fence
	// floor and per-host records.
	guardHostActionsPruned mutationGuard = "fencing-host-actions-pruned"
	// guardHostActionFinishedRecorded: a request's end is recorded in the
	// log before its status says so, and a request the log records as
	// finished is never acted on again.
	guardHostActionFinishedRecorded mutationGuard = "fencing-host-action-finished-recorded"
	// guardHostActionReenrolExactValue: a re-enrolled host is applied only
	// when its record's exact re-key request value was taken by the
	// enrolment state, or is the Host's annotation and still fresh.
	guardHostActionReenrolExactValue mutationGuard = "fencing-host-action-reenrol-exact-value"
	// guardHostActionRefusalFinal: a refusal the host will repeat fails the
	// host for good instead of being retried until notAfter.
	guardHostActionRefusalFinal mutationGuard = "fencing-host-action-refusal-final"
)

// hostActionMutationGuards lists the guards declared in this file.
func hostActionMutationGuards() []mutationGuard {
	return []mutationGuard{guardHostActionAfterConsumed, guardHostActionOnce, guardForceAcquireForgets, guardHostActionConsumedSpec,
		guardHostActionHostOfProvider, guardHostActionJumpTarget, guardHostActionAPIService, guardHostActionDeadline,
		guardHostActionFenceEpoch, guardHostActionRefusalFinal, guardFenceFloorCarried,
		guardFenceOnce, guardFenceFloorBeforeAcquire, guardHostActionsCarried, guardHostActionsPruned, guardHostActionFinishedRecorded,
		guardHostActionReenrolExactValue}
}
