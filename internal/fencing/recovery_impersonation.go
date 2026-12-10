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

import (
	"context"
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An approval is a Kubernetes identity sealed by the admission policy and
// authorised by a SubjectAccessReview. Whoever may impersonate users, groups
// or uids can forge that identity. The reach check lists RBAC (roles, cluster
// roles and their bindings) for impersonation grants and warns on every
// request (condition FencingApproverImpersonable) when a subject besides the
// system:masters group holds one. It is a warning only, and incomplete: a
// webhook or other non-RBAC authorizer is not seen.

// impersonationResources are the resources whose impersonate verb lets a
// subject act as another identity.
var impersonationResources = []string{"users", "groups", "uids", "serviceaccounts", "userextras", "*"}

// grantsImpersonation reports whether rule grants impersonation of an
// identity.
func grantsImpersonation(rule rbacv1.PolicyRule) bool {
	verb := slices.Contains(rule.Verbs, "impersonate") || slices.Contains(rule.Verbs, rbacv1.VerbAll)
	if !verb {
		return false
	}
	group := slices.Contains(rule.APIGroups, "") || slices.Contains(rule.APIGroups, "authentication.k8s.io") ||
		slices.Contains(rule.APIGroups, rbacv1.APIGroupAll)
	if !group {
		return false
	}
	for _, res := range rule.Resources {
		for _, want := range impersonationResources {
			if res == want || (want != "*" && len(res) > len(want) && res[:len(want)+1] == want+"/") {
				return true
			}
		}
	}
	return false
}

// ImpersonationReach lists the subjects (as "Kind/name" or
// "Kind/namespace/name") that RBAC grants impersonation of users, groups,
// uids or ServiceAccounts, other than the system:masters group. r must be
// allowed to list roles, cluster roles and their bindings.
func ImpersonationReach(ctx context.Context, r client.Reader) ([]string, error) {
	crs := &rbacv1.ClusterRoleList{}
	if err := r.List(ctx, crs); err != nil {
		return nil, fmt.Errorf("list ClusterRoles: %w", err)
	}
	roles := &rbacv1.RoleList{}
	if err := r.List(ctx, roles); err != nil {
		return nil, fmt.Errorf("list Roles: %w", err)
	}
	crbs := &rbacv1.ClusterRoleBindingList{}
	if err := r.List(ctx, crbs); err != nil {
		return nil, fmt.Errorf("list ClusterRoleBindings: %w", err)
	}
	rbs := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, rbs); err != nil {
		return nil, fmt.Errorf("list RoleBindings: %w", err)
	}
	impersonating := map[string]bool{}
	for _, cr := range crs.Items {
		if slices.ContainsFunc(cr.Rules, grantsImpersonation) {
			impersonating["ClusterRole/"+cr.Name] = true
		}
	}
	for _, ro := range roles.Items {
		if slices.ContainsFunc(ro.Rules, grantsImpersonation) {
			impersonating["Role/"+ro.Namespace+"/"+ro.Name] = true
		}
	}
	found := map[string]bool{}
	add := func(subjects []rbacv1.Subject) {
		for _, s := range subjects {
			if s.Kind == rbacv1.GroupKind && s.Name == SystemMastersGroup {
				continue
			}
			key := s.Kind + "/" + s.Name
			if s.Namespace != "" {
				key = s.Kind + "/" + s.Namespace + "/" + s.Name
			}
			found[key] = true
		}
	}
	for _, b := range crbs.Items {
		if b.RoleRef.Kind == "ClusterRole" && impersonating["ClusterRole/"+b.RoleRef.Name] {
			add(b.Subjects)
		}
	}
	for _, b := range rbs.Items {
		ref := "ClusterRole/" + b.RoleRef.Name
		if b.RoleRef.Kind == "Role" {
			ref = "Role/" + b.Namespace + "/" + b.RoleRef.Name
		}
		if impersonating[ref] {
			add(b.Subjects)
		}
	}
	out := make([]string, 0, len(found))
	for k := range found {
		out = append(out, k)
	}
	slices.Sort(out)
	return out, nil
}

// noteImpersonation sets the FencingApproverImpersonable condition on e from
// the cached reach result (re-listing RBAC at most every
// impersonationCacheTTL).
func (r *RecoveryReconciler) noteImpersonation(ctx context.Context, e *evaluation) {
	c := &r.impersonation
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.computed || e.now.Sub(c.at) >= impersonationCacheTTL {
		subjects, err := ImpersonationReach(ctx, r.APIReader)
		switch {
		case err != nil:
			c.cond = metav1.Condition{Status: metav1.ConditionUnknown, Reason: ReasonImpersonationUnknown,
				Message: "RBAC roles and bindings could not be listed (experimental.fencing.recoveryImpersonationCheck)"}
		case len(subjects) > 0:
			c.cond = metav1.Condition{Status: metav1.ConditionTrue, Reason: ReasonImpersonable,
				Message: fmt.Sprintf("%d subjects besides system:masters may impersonate users, groups or uids "+
					"and so forge an approver: %s", len(subjects), joinLimited(subjects, 5))}
		default:
			c.cond = metav1.Condition{Status: metav1.ConditionFalse, Reason: ReasonNotImpersonable,
				Message: "no RBAC grant besides system:masters allows impersonation (other authorizers are not checked)"}
		}
		c.at, c.computed = e.now, true
	}
	e.setCondition(RecoveryConditionApproverImpersonable, c.cond.Status, c.cond.Reason, c.cond.Message)
}
