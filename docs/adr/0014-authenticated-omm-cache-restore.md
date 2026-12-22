---
adr: 14
title: Authenticate the durable OMM cache before restore
status: proposed
date: 2026-12-22
last_verified: 2026-12-22
deciders: [thc1006]
supersedes: ["ADR 0007 restore rule that trusts digest, fetch key and owner UID annotations"]
superseded_by: []
implementation: []
tracking:
  - "https://github.com/thc1006/ntn-operators/issues/410"
---

# ADR 0014 — Authenticate the durable OMM cache before restore

## Decision summary

A cache object written by the operator must be distinguishable from one written
by anyone else who can write ConfigMaps in the CR's namespace. ADR 0007's
restore checks do not do that: every value they compare can be computed from
the CR.

Two options are open. Option A keeps the cache next to the CR and adds an
HMAC over the payload and all restore inputs, keyed by a Secret in the operator
namespace. Option B moves the cache into the operator namespace, where tenants
cannot write. This ADR recommends A. The owner picks one before implementation.

## Context

Repository facts, main at 60c70a8:

- `hydrateFromCacheObject` restores a ConfigMap that has the
  `ntn.operators.dev/omm-cache` label, an `omm-digest` annotation equal to the
  plain SHA-256 of the payload, and `omm-owner-uid` and `omm-fetch-key`
  annotations equal to the CR's UID and `fetchInputKey`. The owner reference
  is not checked.
- The object name is derived from namespace, name and UID
  (`ommCacheConfigMapName`); the fetch key is the source type and URL.
- `omm-fetched-at` decides whether `acquireOMMs` serves the restored OMMs
  inside the refresh window without contacting the source.
- `omm-etag` and `omm-last-modified` are not covered by the digest and are
  seeded into the fetcher, so a forged entry with the source's current
  validators gets a 304 and is served as current.
- `--ephemeris-allowed-source-hosts` is checked against the CR URL before
  restore, but the restored OMMs did not come from that host.
- Only ConfigMap storage exists. ADR 0007's Secret and Disabled modes are not
  implemented.

A unit test on the fake client hydrated a hand-made ConfigMap with no owner
reference and `omm-fetched-at` set to now, and `cacheServe` returned
`cacheServeWindow` (#410). Not run on a real cluster.

Who can write ConfigMaps in a namespace is a cluster policy question. Many
clusters give it to namespace editors who are not trusted to choose ephemeris
data or bypass the source host allow-list.

## Decision drivers

- A restored cache must have been written by this operator.
- Keep cold-failover continuity (ADR 0007).
- Keep garbage collection through the owner reference where possible.
- No new cluster-wide read access to Secrets.
- A missing or unusable key costs continuity, never correctness.

## Decision

Pending: the owner chooses A or B. The rules common to both:

- Restore MUST refuse an object the operator cannot authenticate, and report
  the refusal reason (ADR 0007 observability).
- Everything restore uses MUST be authenticated: payload, fetch key, fetched-at,
  owner UID, count, schema version, ETag and Last-Modified.
- Caches written before the change MUST NOT be restored. After upgrade, the
  first successful fetch rewrites them.

### Option A (recommended): HMAC with an operator-held key

- The operator reads a key of at least 256 bits from a Secret in its own
  namespace. The chart creates it; if it is absent, the operator generates it
  once and creates it.
- On persist, the operator writes `omm-mac`: HMAC-SHA256 over a canonical
  encoding of the payload and the annotations listed above, plus the object's
  namespace and name.
- On restore, the operator recomputes the MAC and compares it in constant time.
  A missing annotation or a mismatch refuses the restore.
- RBAC: a namespaced Role for `get` (and `create`, if the operator generates
  the key) on that one Secret. No change to tenant namespaces.
- Key rotation replaces the Secret; caches under the old key are refused until
  their next successful fetch. Supporting a previous key for one rotation MAY
  be added later.

### Option B: cache in the operator namespace

- Cache objects live in the operator namespace, named from the CR's namespace,
  name and UID (the existing hash already includes the namespace).
- A cross-namespace owner reference is not allowed, so deletion needs a
  finalizer on `SatelliteEphemeris` or a sweep that removes caches whose CR UID
  no longer exists.
- RBAC: ConfigMap write moves to a namespaced Role in the operator namespace.
  The ClusterRole keeps the ConfigMap verbs other controllers need (#357).
- Every tenant's element sets share one namespace, which matters for the
  Secret mode in ADR 0007 when it is built.

## Invariants

- Restore never uses a value the operator did not authenticate.
- Losing the key or the cache object loses continuity only; the next fetch
  rebuilds it.
- The ADR 0007 invariants still hold, in particular that restore never makes
  old data fresh.

## Alternatives

**Check the owner reference.** Rejected. Whoever creates the ConfigMap sets
`ownerReferences`; the CR's UID is readable by anyone who can read the CR.

**Make the cache immutable.** Rejected. An attacker creates the object first.

**Digest of payload only (current).** Rejected; it detects corruption, not a
forged writer.

## Failure modes and security

- A: anyone who can read the key Secret can forge caches. That is the operator
  namespace boundary, the same one that protects the operator's own
  credentials.
- A: a forger can still delete or corrupt the object, which costs continuity
  but is detected.
- B: a finalizer stuck on a missing operator blocks CR deletion; the sweep
  variant leaves orphans until the next sweep.

## Compatibility and migration

Existing caches carry no MAC (A) or sit in tenant namespaces (B), so the first
cold start after upgrade has no durable cache until one fetch succeeds. B
leaves old objects in tenant namespaces; they are garbage-collected with their
CR. Rollback to a release without the check accepts the new objects (A) or
ignores them (B).

## Observability

- Restore refusal reasons gain `unauthenticated` (A) or none (B).
- A: a log line and metric when the key Secret is missing or unreadable.

## Test plan

- The #410 forged-ConfigMap test is refused (both options).
- A: changing any one authenticated field (payload, each annotation, name)
  refuses the restore; a MAC under a different key is refused; removing the
  check makes at least one test fail.
- A: missing key Secret: the operator generates it, or runs without the
  durable cache and reports it.
- B: a ConfigMap in the tenant namespace is never read; deleting the CR
  removes the cache.
- HA outage failover E2E still keeps continuity across a leader change.

## Rollout

1. Owner chooses A or B; this ADR becomes accepted with that option.
2. One PR for the restore check and persist change, with tests.
3. One PR for chart, RBAC and the bundle and Nephio copies.

## References

- ADR 0007, `docs/adr/0007-durable-omm-cache.md`.
- #410; #357 for the same pattern in OCUDU ConfigMap adoption.
- Kubernetes owner references and garbage collection:
  https://kubernetes.io/docs/concepts/overview/working-with-objects/owners-dependents/
- RFC 2104, HMAC: https://www.rfc-editor.org/rfc/rfc2104
