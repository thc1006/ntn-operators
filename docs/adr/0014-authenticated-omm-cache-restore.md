---
adr: 14
title: Authenticate the durable OMM cache before restore
status: accepted
date: 2026-12-22
last_verified: 2026-12-22
deciders: [thc1006]
supersedes: ["ADR 0007 restore rule that trusts digest, fetch key and owner UID annotations", "ADR 0007 legacy-name migration"]
superseded_by: []
implementation:
  - "https://github.com/thc1006/ntn-operators/pull/418"
  - "https://github.com/thc1006/ntn-operators/pull/468"
  - "https://github.com/thc1006/ntn-operators/pull/469"
tracking:
  - "https://github.com/thc1006/ntn-operators/issues/410"
---

# ADR 0014 — Authenticate the durable OMM cache before restore

## Decision summary

A cache object written by the operator must be distinguishable from one written
by anyone else who can write ConfigMaps in the CR's namespace. ADR 0007's
restore checks do not do that: every value they compare can be computed from
the CR.

The cache stays next to the CR. Each cache object carries an HMAC over the
payload, every field restore uses, and the object's namespace and name, keyed
by a Secret in the operator namespace. Restore refuses an object without a
valid MAC. Moving the cache into the operator namespace was the other option
and is rejected below.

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
- Keep garbage collection through the owner reference.
- No new cluster-wide read access to Secrets.
- A missing or unusable key costs continuity, never correctness.

## Decision

- The key MUST be at least 256 bits and live in a Secret in the operator
  namespace, named by `--omm-cache-key-secret` (default
  `ntn-operators-omm-cache-key`). When the Secret does not exist, the operator
  creates it with a random key. When two replicas race, the one whose create
  fails reads the winner's key.
- On persist, the operator MUST write `ntn.operators.dev/omm-mac`: HMAC-SHA256
  over a length-prefixed encoding of a version tag, the object's namespace and
  name, the payload, and the fetch key, fetched-at, digest, owner UID, count,
  ETag, Last-Modified and selection annotations.
- On restore, the operator MUST recompute the MAC and compare it in constant
  time before the digest, identity and payload checks. A missing MAC is counted
  as `refused_unsigned`, a wrong one as `refused_mac`.
- Persist MUST skip the write only when the stored object verifies under the
  current key and has the cache label and the same payload digest, owner UID,
  fetch key and selection, so an unchanged payload does not rewrite the object on every
  fetch, and an object with a changed signed field or a removed label is
  rewritten. A payload the 128 cap cut is also rewritten after a later
  download.
- Caches written before this decision carry no MAC and MUST NOT be restored.
  The pre-ADR-0007 legacy name is no longer read, since nothing there is
  signed. The first successful fetch rewrites the cache signed.
- An empty flag, or an unknown operator namespace, turns the durable cache
  off at startup; this is ADR 0007's Disabled mode and is not counted. When
  the key Secret cannot be read or created, persist counts `skipped_no_key`
  and restore does nothing. A failed key read is retried at most once a
  minute.
- RBAC: in the kustomize config and the Helm chart, a namespaced Role grants
  `create` on Secrets in the operator namespace. The existing cluster-wide
  `get` on Secrets covers the read. The OLM bundle MUST NOT grant `create`:
  it supports only AllNamespaces, where OLM grants `permissions`
  cluster-wide, and cluster-wide `create` with `get` would let the operator
  mint a token Secret for any ServiceAccount and read it. Under OLM the
  administrator creates the Secret; until then persist counts
  `skipped_no_key`.
- The key is loaded once per process. Replacing the Secret takes effect on
  restart, and caches signed under the old key are refused on cold reconciles
  until a fetch rewrites them.

## Invariants

- Restore never uses a value the operator did not authenticate.
- Losing the key or the cache object loses continuity only; the next fetch
  rebuilds it.
- The ADR 0007 invariants still hold, in particular that restore never makes
  old data fresh.

## Alternatives

**Cache in the operator namespace.** Rejected. A cross-namespace owner
reference is not allowed, so deletion would need a finalizer on
`SatelliteEphemeris` (a stuck one blocks CR deletion) or a periodic sweep, and
every tenant's element sets would share one namespace, which matters for ADR
0007's Secret mode.

**Check the owner reference.** Rejected. Whoever creates the ConfigMap sets
`ownerReferences`; the CR's UID is readable by anyone who can read the CR.

**Make the cache immutable.** Rejected. An attacker creates the object first.

**Digest of payload only (previous).** Rejected; it detects corruption, not a
forged writer.

## Failure modes and security

- Anyone who can read the key Secret can forge caches. That is the operator
  namespace boundary, which already protects the operator's own credentials.
  The cluster-wide `get` on Secrets means the operator itself can read it; no
  tenant gains anything new.
- `create` with `get` on Secrets in the operator namespace lets the operator
  mint a token Secret for any ServiceAccount in that namespace. The operator
  MUST therefore run in a namespace of its own; installed into a shared one
  such as `kube-system` or `default`, it would gain those accounts' rights.
- A forger can still delete or corrupt the object. That costs continuity and
  is counted (`refused_mac`, or `refused_unsigned` if the MAC is removed), but
  is never served.
- A forger can write back an older object the operator signed for the same
  CR, source and key. It verifies. Its fetched-at is the old one, so the ADR
  0007 freshness gates still apply and it is never served as fresher than it
  is. Preventing replay would need state outside the namespace and is not
  done.
- The Secret is created at runtime, so `helm uninstall` leaves it behind.

## Compatibility and migration

No release wrote a durable cache: ADR 0007's cache landed on main after
v0.7.0. Builds of main from before this decision wrote unsigned caches, so on
those clusters the first cold start after the upgrade refuses them
(`refused_unsigned`) and has no durable cache until one fetch succeeds. Such a
build ignores the MAC annotation, so going back to it restores signed objects,
but it rewrites the cache and leaves the old MAC, so upgrading again refuses
those objects (`refused_mac`) until a fetch rewrites them.

## Observability

- Restore results gain `refused_unsigned` and `refused_mac`.
  `NTNOMMCacheRestoreRefused` alerts on both: outside the main-build upgrade
  above, either means someone other than the operator wrote the object.
- Persist results gain `skipped_no_key`, which `NTNOMMCachePersistFailing`
  already covers.

## Test plan

- The #410 forged ConfigMap is refused (`refused_unsigned`).
- Changing any one signed field (payload, each annotation) after signing, a MAC
  under another key, and a non-hex MAC are refused (`refused_mac`); a copy
  under another name or namespace does not verify; the signed object restores.
- Removing any check, or any field from the MAC, fails at least one test.
- The key Secret is created when missing, reused by a second loader, taken
  from the winner of a create race, rejected when shorter than 32 bytes, and a
  failed read is not repeated within a minute.
- An unsigned object with an unchanged payload is rewritten signed; a signed
  one is not rewritten when the same payload is fetched later; an object
  edited after signing is rewritten.
- Moving bytes between two signed fields changes the MAC.
- HA outage failover E2E still keeps continuity across a leader change.

## Rollout

1. This ADR is accepted with the HMAC option.
2. One PR for the restore check, the key Secret, the Role in the kustomize
   config and chart, and the alert and runbook. They ship together because
   without the Role the cache would be off.

## References

- ADR 0007, `docs/adr/0007-durable-omm-cache.md`.
- #410; #357 for the same pattern in OCUDU ConfigMap adoption.
- Kubernetes owner references and garbage collection:
  https://kubernetes.io/docs/concepts/overview/working-with-objects/owners-dependents/
- RFC 2104, HMAC: https://www.rfc-editor.org/rfc/rfc2104
