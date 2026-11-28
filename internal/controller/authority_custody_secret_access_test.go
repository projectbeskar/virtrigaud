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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
)

// The custody signer is refused while the manager may get, list or watch
// the custody key Secret, any Secret of its namespace or Secrets in all
// namespaces, whether by a review or by a rule limited to named objects.
func TestAuthorityCustodySecretAccess(t *testing.T) {
	ctx := context.Background()
	const ns, name = "virtrigaud-system", "authority-custody"
	c, asked := ssarClient(t, denyAll)
	require.NoError(t, CheckAuthorityCustodySecretAccess(ctx, c, ns, name))
	for _, v := range []string{"get", "list", "watch"} {
		assert.Contains(t, *asked, ns+":"+v+":/secrets:"+name)
		assert.Contains(t, *asked, ns+":"+v+":/secrets")
		assert.Contains(t, *asked, ":"+v+":/secrets")
	}
	for _, key := range []string{ns + ":get:/secrets:" + name, ns + ":watch:/secrets", ":list:/secrets"} {
		c, _ := ssarClient(t, allowOnly(key))
		err := CheckAuthorityCustodySecretAccess(ctx, c, ns, name)
		require.ErrorIs(t, err, ErrAuthorityCustodySecretAccess, key)
		assert.Contains(t, err.Error(), "authority signer sidecar")
	}
	named, _ := rulesClient(t, denyAll, authorizationv1.SubjectRulesReviewStatus{ResourceRules: []authorizationv1.ResourceRule{{
		APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}, ResourceNames: []string{name}}}})
	err := CheckAuthorityCustodySecretAccess(ctx, named, ns, name)
	require.ErrorIs(t, err, ErrAuthorityCustodySecretAccess, "a rule limited to the Secret's name refuses too")

	// Fail closed: a review the authorizer could not evaluate refuses.
	broken, _ := ssarClient(t, func(authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error) {
		return authorizationv1.SubjectAccessReviewStatus{EvaluationError: "webhook down"}, nil
	})
	require.Error(t, CheckAuthorityCustodySecretAccess(ctx, broken, ns, name))
	failing, _ := ssarClient(t, func(authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error) {
		return authorizationv1.SubjectAccessReviewStatus{}, errors.New("no API server")
	})
	require.Error(t, CheckAuthorityCustodySecretAccess(ctx, failing, ns, name))
	require.Error(t, CheckAuthorityCustodySecretAccess(ctx, c, "", name))
}
