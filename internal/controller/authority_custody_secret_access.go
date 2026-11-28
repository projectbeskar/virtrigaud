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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrAuthorityCustodySecretAccess is returned by
// CheckAuthorityCustodySecretAccess when the manager may read the authority
// custody key Secret.
var ErrAuthorityCustodySecretAccess = errors.New("the manager may read the authority custody key Secret")

// authorityCustodySecretReviews lists the reads of the custody key Secret
// the manager must not hold: get, list and watch on the Secret by name, on
// every Secret of its namespace, and on Secrets in all namespaces.
func authorityCustodySecretReviews(namespace, name string) []accessReview {
	var reviews []accessReview
	for _, verb := range ledgerKeyReadVerbs {
		reviews = append(reviews,
			newAccessReview("", secretsResource, "", verb, namespace, name),
			newAccessReview("", secretsResource, "", verb, namespace, ""),
			newAccessReview("", secretsResource, "", verb, "", ""))
	}
	return reviews
}

// CheckAuthorityCustodySecretAccess refuses the custody signer while the
// manager may read the authority custody key Secret namespace/name (the
// generation issuer keys, development builds only) through the API: the
// Secret is mounted into the authority signer sidecar alone, so the manager
// needs no read on it. It asks the API server, with SelfSubjectAccessReviews,
// for get, list and watch on that Secret, on every Secret of its namespace
// and on Secrets in all namespaces, and looks through the manager's rules in
// that namespace (a SelfSubjectRulesReview) for grants limited by
// resourceNames. It fails closed: a review that cannot be created or
// evaluated, or rules that cannot be listed completely, refuse as well.
//
// This is defence in depth against misconfigured RBAC; it does not prove
// that the manager cannot reach the key: a manager that may create workloads
// can still start a pod that mounts the Secret. Nothing here reads a Secret,
// and a refusal names only verbs, resources, namespaces and object names.
func CheckAuthorityCustodySecretAccess(ctx context.Context, c client.Client, namespace, name string) error {
	if namespace == "" || name == "" {
		return errors.New("check the authority custody key Secret access: no Secret named")
	}
	allowed, err := runAccessReviews(ctx, c, authorityCustodySecretReviews(namespace, name))
	if err != nil {
		return err
	}
	inRules, rerr := reviewRulesIn(ctx, c, namespace, []forbiddenRule{{resource: secretsResource, verbs: ledgerKeyReadVerbs}})
	if rerr != nil && len(allowed) == 0 {
		return rerr
	}
	allowed = append(allowed, inRules...)
	if len(allowed) > 0 && !mutationOff(guardCustodySecretReadReview) {
		return fmt.Errorf("%w: it may %s; the custody key Secret is mounted into the authority signer sidecar only, and the "+
			"manager's ServiceAccount must have no read on it (see docs/authority-custody.md)",
			ErrAuthorityCustodySecretAccess, strings.Join(allowed, ", "))
	}
	return nil
}
