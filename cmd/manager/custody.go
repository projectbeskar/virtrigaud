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

package main

import (
	"context"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// custodySetup is the operation-grant custody signer (development builds
// only): the signer, and what it adds to the manager once the manager
// exists (its startup Secret access check and its leader-only grant-key
// loop).
type custodySetup struct {
	// signer signs every grant; it holds a grant key only on the leader.
	signer operation.Signer
	// attach runs the startup check and adds the grant-key loop to mgr.
	attach func(ctx context.Context, restConfig *rest.Config, mgr ctrl.Manager) error
}
