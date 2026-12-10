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
- it has no critical extension the verifier does not handle and no extended key usage
  other than "any" (either would make chain verification on the hosts fail or narrow it);
- its only URI subject alternative name is
  `spiffe://<trust domain>/virtrigaud/authority/<install id hex>/g<g>`, naming this
  install and exactly generation g;
- it carries both issuer roles, as certificate policies: `grant-issuer` (it certifies
  grant-signing keys) and `eal` (it signs authority log records). The role identifiers
  are `2.25.221153114478189080533477121074187433456.1` and `.2` (a UUID arc, no
  registration needed). The extension is not critical, so verifiers that ignore roles
  (the per-host agents today) still accept chains under the issuer;
- it is valid when it is verified.

The trust domain and install id it must name are never "any": the manager takes them
from its operation signer, and `vrtg authority certify-issuer` from the flags its user
types. Authority log records are verified against the trust domain as well as the
install id.

`vrtg-authority-signer issue` and `vrtg authority certify-issuer` both issue
certificates with the two roles. Issuers issued before the roles existed still work for
signing; they are not counted as certified by the checks below unless an authority log
already records them.

## The issuer ConfigMap and its admission policy

The certificate (public data, PEM) is published in the ConfigMap
`virtrigaud-authority-issuer-g<g>` in the manager namespace, under the single key
`issuer.crt`, with two annotations naming the approved request the certification was
made for: `fencing.virtrigaud.io/request-uid` and `fencing.virtrigaud.io/spec-digest`
(64 lowercase hexadecimal characters). The manager refuses an issuer ConfigMap without
them, and records both in the authority log with the certificate's digest
(`issuer_certified` carries the certificate digest, the request uid and the spec
digest).

The `virtrigaud-authority-objects` admission policy (see
[fencing-authority.md](fencing-authority.md)) matches these ConfigMaps by name:

- **CREATE**: only by a member of the ceremony group whose user name is not a system
  identity (`system:`), never by the manager's ServiceAccount, and only with both request
  annotations (a request uid of 1 to 128 characters and a 64-character spec digest). The group is `virtrigaud-ceremony` by default; set it with the chart
  value `experimental.fencing.ceremonyGroup` and start the manager with the same
  `--dev-fencing-ceremony-group`. The manager compares the installed policy with the one
  it builds for its group and holds every fencing Provider when they differ, so a
  policy that drops the issuer rules or names another group is refused. The group must
  be 1 to 256 printable characters, without a quote or a backslash, and must not start
  with `system:`; the chart refuses to render otherwise.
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
  --trust-domain cluster.local \
  --install-id 0123456789abcdef0123456789abcdef \
  --manager-namespace virtrigaud-system \
  --custody-secret virtrigaud-system/authority-custody \
  --anchor-key-file ./authority-anchor/anchor.key \
  --log-s3-bucket authority-log --log-s3-endpoint https://s3.example \
  --log-credentials-dir ./log-read-credentials
```

The tool runs with your own kubeconfig and your own credentials for the log's store
(read access is enough). You type the trust domain and the install id (`--trust-domain`,
`--install-id`): every issuer in the custody Secret must verify under the Secret's
anchor, with the issuer profile at its own generation, and name exactly that authority;
the anchor key must match the Secret's `anchor.crt`. (The manager publishes no identity
to compare with yet.) It reads, shows and checks, failing closed at every step:

1. The request: the authority the issuer will name, uid, every field the spec digest
   covers (action, requester, Provider and additional Providers, hosts, excluded hosts,
   reason, ticket, `notAfter`, and the parameters, with a supplied record's length and
   SHA-256 digest and the expected head), the spec digest (computed by the tool; it must
   equal the one the manager published and, with `--expect-spec-digest`, the one you
   expect), the phase (it must be `Approved` or `AwaitingIssuer`), the action (it must
   advance the generation), `notAfter` (not passed), and the proposed generation g from
   `status.generation.proposed`. Every value from the cluster or the log is printed
   quoted, and control characters are replaced, so no reason, name or group can inject
   escape sequences or lines into the screen.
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
   [Certified generations](#certified-generations). When every covered head matches the
   request's `expectedHead` (the verified-current case), g must be the next generation.

Then it asks you to type `certify <g>`. With `--yes` it does not ask, but only together
with `--expect-spec-digest`. After the confirmation it trusts nothing it read before:
it reads the request again (same uid and spec digest, still before `notAfter`, still
proposing g), lists the approvals again (a rejection refuses), and checks that g's issuer
ConfigMap is still absent. Then it:

- draws generation g's issuer key, signs its certificate with the anchor key (both
  roles, valid for `--issuer-validity`, default one year), and writes
  `issuer-g<g>.crt` and `issuer-g<g>.key` into the custody Secret (an update conditional
  on the Secret as read). The key is never printed;
- creates the issuer ConfigMap with the certificate and the request annotations.

A run stopped between the two writes resumes: the issuer already in the custody Secret
is checked (its key must match its certificate) and published. Restart the authority
signer afterwards so that it loads the new generation. The anchor key file must give
is opened without following a symbolic link and must be a regular file owned by you
with mode `0600` or stricter (checked on the open file, so it cannot be swapped between
the check and the read). It must match the custody Secret's `anchor.crt`.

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

The Role lets its subjects create **any** ConfigMap in the manager namespace: RBAC cannot
limit `create` by name. The admission policy still stops them from creating a floor
record, initialised marker or tombstone (manager only) and from changing or deleting any
authority object, but other ConfigMaps in that namespace (for example the chart's own)
are open to creation. Bind it only to the ceremony principal.

The names `virtrigaud-ceremony` (ClusterRole) and the ceremony Role are fixed, like the
other cluster-wide names of the development fencing values: one such release per
cluster.

## How it is tested

- Issuer certificate verification: one refusal per rule (another anchor, path length,
  not a CA, another generation, install or trust domain, no trust domain, a missing
  role, an extended key usage, an unhandled critical extension, outside its validity),
  and the ConfigMap's shape and request annotations.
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
  and generation refusals, a resumed run, the anchor key file checks (symbolic link,
  mode, not a regular file), a reason full of escape sequences and line breaks, the typed
  authority against the Secret, changes made while the confirmation is typed, the phase
  and the verified-current rule.
- Named mutation guards for each rule (`hack/agent-mutation.sh`).

## Not implemented yet

- The manager does not propose generations (`status.generation.proposed` is set by
  nothing yet), does not read issuer ConfigMaps on its own, and does not publish the
  `IssuerRecordAnomaly` condition on any object: the verification, the count and the
  metric exist for the step that will.
- KMS and HSM custodies and their issuer records.
- `vrtg authority sign-approvers` (the regulated profile's approver list).
