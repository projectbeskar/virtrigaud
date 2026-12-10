# Authority issuer certification (fencing authority, development builds only)

> **Development builds only.** Everything here exists only in a manager and a `vrtg`
> built with the `virtrigaud_dev` build tag, with the development fencing values of the
> chart. Release builds have no `vrtg authority` command and render none of it.

After a restore of the fencing authority, the installation moves to a new authority
generation g. A new generation needs a new issuer key, certified by the authority
anchor. The anchor key is never in the cluster and never held by the manager: a person,
the **ceremony principal**, certifies g's issuer with it. This page describes that step,
the objects it writes, and how the manager decides which generations are certified.

What carries out a restore (proposing g, writing the authority log records, moving the
Lease and the floor records, re-attesting hosts) is not implemented yet; see
[Not implemented yet](#not-implemented-yet). The certification step and its checks are.

## Contents

- [The issuer certificate](#the-issuer-certificate)
- [The issuer ConfigMap and its admission policy](#the-issuer-configmap-and-its-admission-policy)
- [Certified generations](#certified-generations)
- [vrtg authority certify-issuer](#vrtg-authority-certify-issuer)
- [RBAC for the ceremony principal](#rbac-for-the-ceremony-principal)
- [How it is tested](#how-it-is-tested)
- [Not implemented yet](#not-implemented-yet)

## The issuer certificate

Generation g's issuer certificate counts only when all of these hold:

- it is signed by the authority anchor;
- it is a CA with path length 0 that may sign certificates, with an ECDSA P-256 key;
- its only URI subject alternative name is
  `spiffe://<trust domain>/virtrigaud/authority/<install id hex>/g<g>`, naming this
  install and exactly generation g;
- it carries both issuer roles, as certificate policies: `grant-issuer` (it certifies
  grant-signing keys) and `eal` (it signs authority log records). The role identifiers
  are `2.25.221153114478189080533477121074187433456.1` and `.2` (a UUID arc, no
  registration needed). The extension is not critical, so verifiers that ignore roles
  (the per-host agents today) still accept chains under the issuer;
- it is valid when it is verified.

`vrtg-authority-signer issue` and `vrtg authority certify-issuer` both issue
certificates with the two roles. Issuers issued before the roles existed still work for
signing; they are not counted as certified by the checks below unless an authority log
already records them.

## The issuer ConfigMap and its admission policy

The certificate (public data, PEM) is published in the ConfigMap
`virtrigaud-authority-issuer-g<g>` in the manager namespace, under the single key
`issuer.crt`.

The `virtrigaud-authority-objects` admission policy (see
[fencing-authority.md](fencing-authority.md)) matches these ConfigMaps by name:

- **CREATE**: only by a member of the ceremony group, and never by the manager's
  ServiceAccount. The group is `virtrigaud-ceremony` by default; set it with the chart
  value `experimental.fencing.ceremonyGroup` and start the manager with the same
  `--dev-fencing-ceremony-group`. The manager compares the installed policy with the one
  it builds for its group and holds every fencing Provider when they differ, so a
  policy that drops the issuer rules or names another group is refused. The group must
  not contain a quote or a backslash and must not start with `system:`.
- **UPDATE**: nobody (a certificate is never replaced; a new generation gets a new
  ConfigMap).
- **DELETE**: nobody while the namespace is live (an uninstall that deletes the
  namespace is not wedged).

The manager verifies the certificate itself, reading the ConfigMap uncached, and records
its digest in the authority log of each Provider (`issuer_certified`, see
[fencing-authority-log.md](fencing-authority-log.md#incarnations-and-generation-advances)).
The log copy survives an etcd restore that loses the ConfigMap.

## Certified generations

When the manager allocates a new generation, it counts only certified generations
above the generation in force:

- a generation counts when its issuer ConfigMap verifies, or an authority log records it
  as certified, and the two digests agree where both exist;
- with a custody issuer record (the enumeration of issuer keys only the ceremony
  principal can extend, which KMS and HSM custodies provide), the generation must also
  be in the record; the Secret minimum has no issuer record;
- going up from the generation in force, a certified generation more than M + 1 = 257
  above the highest certified one before it does not count.

Anything else (an issuer record entry without a certificate, a certificate the record
lacks, a digest other than the logged one, a jump beyond the margin) is an
**IssuerRecordAnomaly**: it is ignored for allocation, the gauge
`virtrigaud_fencing_issuer_record_anomalies` counts it, and the condition
`IssuerRecordAnomaly` names it.

A proposed generation must exceed every certified generation and lie at most M + 1
above the highest. A restore whose heads were all verified current proposes the next
generation; one whose heads were not takes the margin.

## vrtg authority certify-issuer

```bash
go build -tags virtrigaud_dev -o vrtg ./cmd/vrtg

vrtg authority certify-issuer \
  --request virt-a/restore-2026-12-11 \
  --manager-namespace virtrigaud-system \
  --custody-secret virtrigaud-system/authority-custody \
  --anchor-key-file ./authority-anchor/anchor.key \
  --log-s3-bucket authority-log --log-s3-endpoint https://s3.example \
  --log-credentials-dir ./log-read-credentials
```

The tool runs with your own kubeconfig and your own credentials for the log's store
(read access is enough). It reads, shows and checks, failing closed at every step:

1. The request: uid, action (it must advance the generation), spec digest (computed by
   the tool; it must equal the one the manager published and, with
   `--expect-spec-digest`, the one you expect), reason, ticket, `notAfter` (not
   passed), and the proposed generation g from `status.generation.proposed`.
2. Every covered Provider (the target and each additional one), whose uid must be the
   one the request names.
3. The sealed requester and every approval, and the authorisation of each person again,
   with `SubjectAccessReview`s made with **your** credentials: if you may not create
   reviews, or the authorizer cannot decide, the tool stops. The requester must be
   allowed the action on every covered Provider; enough distinct approvers (one in the
   standard profile) must be allowed `approve` on every covered Provider; a rejection
   stops the tool. In the regulated profile no approval counts yet.
4. Every covered Provider's authority log, read by the tool itself (verified to the
   anchor, read only): the request must be recorded as consumed with the same spec
   digest; the tool shows the `request_consumed` records with the approvers' identity
   digests, and each old head, compared with the request's `expectedHead` when there is
   one.
5. The issuer ConfigMaps (those that verify are certified; g must have none yet) and the
   certifications the logs record; g must pass the checks of
   [Certified generations](#certified-generations).

Then it asks you to type `certify <g>`. With `--yes` it does not ask, but only together
with `--expect-spec-digest`. On confirmation it:

- draws generation g's issuer key, signs its certificate with the anchor key (both
  roles, valid for `--issuer-validity`, default one year), and writes
  `issuer-g<g>.crt` and `issuer-g<g>.key` into the custody Secret (an update conditional
  on the Secret as read). The key is never printed;
- creates the issuer ConfigMap with the certificate.

A run stopped between the two writes resumes: the issuer already in the custody Secret
is checked (its key must match its certificate) and published. Restart the authority
signer afterwards so that it loads the new generation. The anchor key file must give
nobody but its owner any access (mode `0600` or stricter) and must match the custody
Secret's `anchor.crt`.

Only the Secret-minimum custody is implemented. KMS and HSM custodies, where the issuer
key is created by the ceremony principal inside the key service, fit the same step
behind the tool's custody interface.

## RBAC for the ceremony principal

With `experimental.fencing.enabled` the chart renders, bound to nobody:

- the ClusterRole `virtrigaud-ceremony`: `get` and `list` on recovery requests,
  approvals and Providers, `create` on `subjectaccessreviews`;
- the Role `virtrigaud-ceremony` in the release namespace: `get`, `list` and `create` on
  ConfigMaps.

Bind them to the ceremony principal's user or group, add that user to the ceremony
group, and grant `get` and `update` on the custody Secret separately (by
`resourceNames`). The admission policy, not RBAC, is what stops anyone outside the
ceremony group from creating an issuer ConfigMap.

## How it is tested

- Issuer certificate verification: one refusal per rule (another anchor, path length,
  not a CA, another generation, install or trust domain, a missing role, outside its
  validity), and the ConfigMap's shape.
- The certified-generation count: logged-only certifications, digest mismatches, the
  margin, an issuer record with uncertified entries and certificates it lacks; the
  proposal checks.
- The admission policy on a real API server (envtest): the ceremony group creates, the
  manager, other users and cluster administrators do not; nobody updates or deletes. The
  chart renders exactly the Go policy for a configured group and refuses an unquotable
  one.
- `vrtg authority certify-issuer` against fakes: a full certification whose custody
  directory the signer sidecar loads, the confirmation and `--yes` rules, authorisation
  failing closed (reviews forbidden, undecided, requester or approver denied), the log
  and generation refusals, a resumed run, and the anchor key file checks.
- Named mutation guards for each rule (`hack/agent-mutation.sh`).

## Not implemented yet

- The manager does not propose generations (`status.generation.proposed` is set by
  nothing yet), does not read issuer ConfigMaps on its own, and does not publish the
  `IssuerRecordAnomaly` condition on any object: the verification, the count and the
  metric exist for the step that will.
- KMS and HSM custodies and their issuer records.
- `vrtg authority sign-approvers` (the regulated profile's approver list).
