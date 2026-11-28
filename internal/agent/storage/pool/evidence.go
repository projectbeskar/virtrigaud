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

package pool

import "context"

// VMMEvidence is the no-VMM evidence adoption needs before it moves a
// binding: the VM scope is verified and no VM leaf under it is populated,
// and, per binding, the VM's leaf is absent or unpopulated. Any probe error
// is "unknown", never "absent".
type VMMEvidence interface {
	// ScopeQuiet verifies the VM scope and reports whether no VM leaf under
	// it is populated. An error means the scope cannot be verified.
	ScopeQuiet(ctx context.Context) (bool, error)
	// LeafEmpty reports whether the VM's leaf is absent or unpopulated. An
	// error means unknown.
	LeafEmpty(ctx context.Context, vmUID string) (bool, error)
}
