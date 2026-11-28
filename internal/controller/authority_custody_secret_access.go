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
var ErrAuthorityCustodySecretAccess = errors.New("the manager may read the authority custody key Secret, or gain that access")

// authorityCustodySecretReviews lists the accesses that refuse the custody
// signer, as hostEnrolmentSecretReviews does for the sub-CA key:
//
//   - get, list and watch on the custody key Secret by name, on every Secret
//     of its namespace, and on Secrets in all namespaces;
//   - in its namespace, update and patch on pods, and pods/exec,
//     pods/attach and pods/ephemeralcontainers (a running pod there could
//     read the mounted key, the authority signer sidecar's included);
//   - get and create on nodes/proxy;
//   - the escalation primitives that would let the manager grant itself any
//     of the above: impersonate on users and groups, and on serviceaccounts,
//     create on serviceaccounts/token, create, update and patch on
//     rolebindings, and bind and escalate on roles and clusterroles (each in
//     all namespaces and in the key's namespace); create, update and patch
//     on clusterrolebindings.
func authorityCustodySecretReviews(namespace, name string) []accessReview {
	var reviews []accessReview
	for _, verb := range ledgerKeyReadVerbs {
		reviews = append(reviews,
			newAccessReview("", secretsResource, "", verb, namespace, name),
			newAccessReview("", secretsResource, "", verb, namespace, ""),
			newAccessReview("", secretsResource, "", verb, "", ""))
	}
	for _, sub := range []string{execSubresource, attachSubresource} {
		for _, verb := range podExecVerbs {
			reviews = append(reviews, newAccessReview("", podsResource, sub, verb, namespace, ""))
		}
	}
	for _, verb := range ephemeralContainerVerbs {
		reviews = append(reviews, newAccessReview("", podsResource, ephemeralSubresource, verb, namespace, ""))
	}
	for _, verb := range podWriteVerbs {
		reviews = append(reviews, newAccessReview("", podsResource, "", verb, namespace, ""))
	}
	for _, verb := range nodeProxyVerbs {
		reviews = append(reviews, newAccessReview("", nodesResource, proxySubresource, verb, "", ""))
	}
	for _, resource := range []string{usersResource, groupsResource} {
		reviews = append(reviews, newAccessReview("", resource, "", verbImpersonate, "", ""))
	}
	for _, ns := range []string{"", namespace} {
		reviews = append(reviews,
			newAccessReview("", serviceAccountsResource, "", verbImpersonate, ns, ""),
			newAccessReview("", serviceAccountsResource, tokenSubresource, verbCreate, ns, ""))
		for _, verb := range objectWriteVerbs {
			reviews = append(reviews, newAccessReview(rbacAPIGroup, roleBindingsResource, "", verb, ns, ""))
		}
		for _, resource := range []string{rolesResource, clusterRolesResource} {
			for _, verb := range []string{verbBind, verbEscalate} {
				reviews = append(reviews, newAccessReview(rbacAPIGroup, resource, "", verb, ns, ""))
			}
		}
	}
	for _, verb := range objectWriteVerbs {
		reviews = append(reviews, newAccessReview(rbacAPIGroup, clusterRoleBindingsResource, "", verb, "", ""))
	}
	return reviews
}

// authorityCustodyForbiddenRules are the accesses the rules review refuses in
// the key's namespace, whatever a rule's resourceNames: the escalation
// primitives and nodes/proxy (forbiddenRulesFor with no key), Secret reads,
// and the pod accesses of authorityCustodySecretReviews.
func authorityCustodyForbiddenRules() []forbiddenRule {
	return append(forbiddenRulesFor(&HostEnrolmentConfig{}),
		forbiddenRule{resource: secretsResource, verbs: ledgerKeyReadVerbs},
		forbiddenRule{resource: podsResource, subresource: execSubresource, verbs: podExecVerbs},
		forbiddenRule{resource: podsResource, subresource: attachSubresource, verbs: podExecVerbs},
		forbiddenRule{resource: podsResource, subresource: ephemeralSubresource, verbs: ephemeralContainerVerbs},
		forbiddenRule{resource: podsResource, verbs: podWriteVerbs})
}

// CheckAuthorityCustodySecretAccess refuses the custody signer while the
// manager may read the authority custody key Secret namespace/name (the
// generation issuer keys, development builds only) through the API, enter a
// pod of its namespace, or grant itself either: the Secret is mounted into
// the authority signer sidecar alone, so the manager needs none of it. It
// asks the API server, with SelfSubjectAccessReviews, for each access
// authorityCustodySecretReviews lists, and looks through the manager's rules
// in that namespace (a SelfSubjectRulesReview) for grants limited by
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
	inRules, rerr := reviewRulesIn(ctx, c, namespace, authorityCustodyForbiddenRules())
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
