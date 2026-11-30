# Authority custody (development builds only)

> **Development builds only.** Everything on this page exists only in binaries built with
> the `virtrigaud_dev` build tag. A release manager does not define the custody flags (it
> stops at flag parsing when one is given), a release `vrtg-authority-signer` refuses every
> subcommand, and the chart renders nothing of it by default.

The manager signs every operation grant it sends to a per-host agent. With the
development signer (`--dev-operation-signer-key-file`, see
[Operation grants: manager side](operation-grants-manager.md#the-development-signer)) the
manager process holds the anchor key itself. Custody moves the long-lived keys out of the
manager: an **authority signer sidecar** in the manager pod holds the generation issuer
keys, and the manager holds only a short-lived **grant key** that the sidecar certifies.

## Key hierarchy

| Key | Held by | Use | Certificate |
|---|---|---|---|
| Authority anchor | the operator, offline | certifies one issuer per authority generation | self-signed, path length 1; pinned by every agent in `grant-anchors.pem` |
| Generation issuer *g* | the sidecar (read from the custody key Secret) | certifies grant keys | path length 0 CA, URI SAN `spiffe://<trust domain>/virtrigaud/authority/<install>/g<g>`, signed by the anchor |
| Grant key | the leader manager's memory | signs every grant | leaf, URI SAN `…/g<g>/grant`, key usage `digitalSignature` only, no extended key usage, valid one hour |

The agent binds a grant's `authority_generation` and `install_id` to the ones its chain's
issuer names, and refuses a grant-key leaf valid for longer than one hour and five minutes
([Generation binding](operation-grants-manager.md#generation-binding)).

## What the sidecar does

`vrtg-authority-signer serve` listens on a Unix socket only. It has no network listener.

- **Who may connect.** The socket has mode `0660`. `--allowed-peer-uid` names the manager's
  user: the sidecar reads the connecting process's user from the kernel (`SO_PEERCRED`,
  Linux only) and closes every connection from another user before reading a byte. It is
  required: `serve` refuses to start without it unless `--allow-any-peer` opts out of the
  check explicitly (and refuses both together). The chart passes the manager's user.
- **Certifying a grant key.** The request carries a generation and an ECDSA P-256 public
  key, nothing else. A request with any other field is refused, so a caller cannot ask
  for a validity. The sidecar sets the leaf's validity from its own clock: from five
  minutes before now to one hour after, so an agent whose clock is up to five minutes
  behind accepts a fresh key, and the span is exactly the one hour and five minutes agents
  accept. It refuses a key that is not P-256, a generation it holds
  no issuer for, and a generation whose issuer does not cover the whole new validity.
- **Rate limit.** At most 10 certifications at once, refilled at one per minute. A leader
  asks about twice an hour.
- **Logs.** One line per certification: the kind, the generation, short SHA-256
  fingerprints of the public key and the leaf, and the leaf's `notAfter`. No key material
  and no request bytes.
- **Reading the issuers.** At start, the sidecar reads the mounted custody key Secret. It
  refuses to start on: a missing or malformed anchor; an issuer certificate without its
  key, or a key without its certificate; an issuer that is not a path length 0 CA with a
  P-256 key, does not verify to the anchor now, or names another generation than its file
  name; issuers naming different installations or trust domains; a key that does not match
  its certificate; a key file that other users may read or that anyone but its owner may
  write (`0400` and `0440` are fine); any other file.

The sidecar's calls are internal to the pod (JSON over HTTP on the socket:
`POST /v1/grant-keys`, `GET /v1/generations`, `GET /v1/chain?generation=<g>`,
`POST /v1/authority-records`). They are not a public contract.

**Authority log records** (development builds only, see
[fencing-authority-log.md](fencing-authority-log.md)): `POST /v1/authority-records`
signs an external authority log record with generation g's issuer key in its record
role. The sidecar signs only an input that is the frame of a well-formed
`provider.v1.EALRecord` of its install at g (the authority domain separator, the record
body type, a body that decodes strictly with record version 1 and the fields every
record carries), so the issuer key signs nothing else through this path. It has its own
rate limit (a burst of 200, one more every half second) and logs one line per record
with the generation and a digest of the input only. The manager checks the answer
before it uses it: the issuer verifies to the pinned anchor and names the manager's
generation, and the signature verifies under it.

The sidecar signs records **only for its highest certified generation** (`403` for any
other): a retired generation's issuer key, which may still sit in the Secret, signs no
record. The manager also takes the highest generation at start. So do not pre-stage the
next generation's issuer in the custody Secret before the manager is meant to move to
it: a sidecar restarted with it signs only for the new generation, the running manager's
appends for its own generation are refused, and every fencing Provider is held until the
manager restarts on the new generation. That fails closed; it is not a way to rotate.

## What the manager does

Started with `--dev-authority-custody-socket`, `--dev-authority-custody-key-secret` and
`--dev-operation-intent-key-file` (all three together; not together with
`--dev-operation-signer-key-file`), the manager:

1. **At start**, waits up to two minutes for the sidecar, takes the **highest** generation
   it holds, and pins that generation's anchor after checking that the issuer verifies to
   it and names the sidecar's installation and trust domain. The generation stays fixed
   until the manager restarts.
2. **Refuses to start while it may read the custody key Secret, or gain that access.** It
   asks the API server, with SelfSubjectAccessReviews, whether it may:
   - get, list or watch that Secret, any Secret of its namespace, or Secrets in all
     namespaces;
   - in that namespace, update or patch pods, or use `pods/exec`, `pods/attach` or
     `pods/ephemeralcontainers` (a running pod there, the sidecar included, holds the
     mounted key);
   - get or create `nodes/proxy`;
   - impersonate users, groups or ServiceAccounts, create `serviceaccounts/token`, create,
     update or patch RoleBindings, or bind or escalate Roles and ClusterRoles (each in all
     namespaces and in that namespace), or write ClusterRoleBindings.

   It also looks through its rules in that namespace for the same accesses limited to
   named objects. Any allowed access refuses, and so does a review that cannot be created
   or evaluated (fail closed). Kubernetes grants
   every authenticated user these reviews (`system:basic-user`), so no rule is added.
3. **On the leader only**, draws an ECDSA P-256 grant key in memory and has the sidecar
   certify it. Before using the certificate it checks it as an agent would: the leaf
   carries its key, has the grant-signing profile, names the pinned generation with the
   grant role, is valid for at most one hour and five minutes and for at least the next
   30 minutes, and verifies through the generation's issuer to the pinned anchor.
4. **Replaces the grant key** once it is 30 minutes old, so a key always has at least 30
   minutes left, well beyond a grant's default five-minute lifetime. A grant whose
   validity the current key does not cover is refused at signing. While a replacement
   fails, the current key is used until then, and the replacement is retried with a
   back-off from 10 seconds to 2 minutes.
5. **Repeats the Secret access check** before every round of that loop (at least every
   five minutes). While it fails, the leader drops its grant key and signs nothing. Each
   check and each call to the sidecar has 30 seconds (`custody.RoundCallTimeout`, and a
   REST client timeout of 30 seconds for the reviews): a check that does not answer in
   time counts as failed, so a hung API server cannot keep the leader signing with a key
   it should have dropped.
6. **Forgets the grant key** when it loses leadership or stops (the process exits).

A manager that is not the leader, or has no certified key yet, refuses to sign: nothing
is sent to a Provider whose type requires operation identity until it has one.

The operation-intent MAC key (the key that authenticates operation-intent Secrets and
receipt tags) is the manager's own: `--dev-operation-intent-key-file` names a file of 64
lowercase hexadecimal characters (32 random bytes). With the development signer that key
was derived from the anchor key. Switching a manager from the development signer to
custody therefore changes it, and intent Secrets written before the switch no longer
authenticate (their VMs are held).

## Setting it up

These are the offline steps of the Secret minimum. Run them on a workstation, not in the
cluster. Keep the anchor key off the cluster.

```bash
# Build the sidecar binary (development build).
go build -tags virtrigaud_dev -o vrtg-authority-signer ./cmd/vrtg-authority-signer

# Once per installation: the anchor and a random install id, in a new directory.
./vrtg-authority-signer init-anchor --out-dir ./authority-anchor

# Once per generation: certify its issuer (90 days by default; --valid-for to change).
./vrtg-authority-signer issue --anchor-dir ./authority-anchor \
  --trust-domain cluster.local --generation 1 --out-dir ./authority-custody
```

`init-anchor` writes `anchor.crt` (pin it in every agent's `grant-anchors.pem`),
`anchor.key` (mode `0600`; keep it offline) and `install-id`. `issue` writes `anchor.crt`,
`issuer-g1.crt` and `issuer-g1.key` into the output directory: that directory is the
custody key Secret. Neither step overwrites anything: `init-anchor` needs a new directory,
and `issue` creates each file exclusively, refuses a generation already issued there, and
refuses a directory whose `anchor.crt` is another anchor's (run it again with another
`--generation` to add one). Create both Secrets in the release namespace:

```bash
kubectl -n virtrigaud-system create secret generic authority-custody \
  --from-file=./authority-custody
kubectl -n virtrigaud-system create secret generic operation-intent-key \
  --from-literal=intent="$(openssl rand -hex 32)"
```

Grant nobody read access to `authority-custody`. Only the kubelet reads it, to mount it
into the sidecar.

### Helm

```yaml
rbac:
  secrets:
    scope: namespaced          # required: the cluster scope reads every Secret
    providerNamespaces: [virt-a]
experimental:
  authorityCustody:
    enabled: true
    developmentBuild: true
    image:
      repository: registry.example/vrtg-authority-signer   # your development build
      tag: dev
    keySecret: authority-custody
    intentKeySecret: operation-intent-key
    runAsUser: 65533            # must differ from the manager's user
```

The chart adds the `authority-signer` container to the manager pod. It runs as its own
user, with a read-only root filesystem, no capabilities and no ports. The two containers
share only an in-memory socket directory. The custody key Secret is mounted into the
sidecar alone (mode `0440`, readable through the pod's `fsGroup`). The intent key Secret is
mounted into the manager alone. The pod sets `automountServiceAccountToken: false`, and the
ServiceAccount token, the cluster CA and the namespace are projected into the manager
container alone, so the sidecar holds no API credential. The chart starts the manager with
the three custody flags. It adds no RBAC.

Rendering fails when the custody key Secret would be readable by the manager: with
`rbac.secrets.scope: cluster`, with the release namespace in
`rbac.secrets.providerNamespaces` or `workloadNamespaces`, or with an `rbac.additionalRules`
entry covering Secrets. It also fails when `keySecret` and `intentKeySecret` are the same
Secret, when `keySecret` is the host ledger key Secret, when the sidecar would share the
manager's user, and without `developmentBuild: true`, an image repository and tag. The
manager image stays the manager image. The release image carries no
`vrtg-authority-signer`, so build an image that holds `/vrtg-authority-signer`.

## What custody does not separate

The manager's check (above) refuses every one of these paths it can see in the manager's
RBAC: Secret reads; entering or changing a pod in the key's namespace (`pods/exec`,
`pods/attach`, `pods/ephemeralcontainers`, pod update or patch); `nodes/proxy`;
impersonation; `serviceaccounts/token`; RoleBinding and ClusterRoleBinding writes; and
`bind` or `escalate` on roles. It reviews all namespaces and the key's namespace only, so a
Role in a third namespace is not seen. What remains:

- **The manager can still start workloads.** A manager that may create Deployments (it
  runs the Provider Deployments) can start a pod that mounts the custody key Secret, or
  runs under another ServiceAccount. The Secret access check and the chart's render checks
  are defence in depth against misconfigured RBAC, not proof that the manager cannot
  reach the key. Restrict workload creation in the release namespace with an admission
  policy.
- **A compromised manager can ask for grant keys.** It can have the sidecar certify keys
  for itself, at the rate limit. Each lives one hour at most, and agents refuse a longer
  leaf in any case. It cannot create a new generation: only the holder of the anchor key
  can certify an issuer.
- **A compromised sidecar holds every issuer key in the Secret.** Moving to a new
  generation needs a new issuer from the offline anchor.

## Not implemented yet

- Other custody backends (cloud KMS, PKCS#11, Vault Transit, an off-cluster signing
  service). The sidecar's backend interface is where they plug in.
- An issuer record: the Secret minimum cannot tell a removed generation from one that never
  existed.
- Taking the generation from the leader's election state, and advancing it while the
  manager runs (restart the manager after adding a generation).
- Raising the agents' minimum generation: agents bind the generation to the chain but still
  verify with the minimum generation 1.
- Comparing the trust domain of a grant chain with the agent's own.
