# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in NTN K8s Operators, please report it responsibly.

**Do NOT open a public GitHub issue for security vulnerabilities.**

Instead, please email: **caake2025@gmail.com**

Include:
- Description of the vulnerability
- Steps to reproduce
- Potential impact
- Suggested fix (if any)

## Response Timeline

- **Acknowledgment**: Within 48 hours of report
- **Assessment**: Within 7 days
- **Fix**: Targeted within 30 days for critical issues

## Supported Versions

| Version | Supported |
|---------|-----------|
| 0.7.x   | Yes       |
| < 0.7.0 | No        |

## Security Measures

This project implements the following security practices:

- **SSRF prevention**: The HTTP clients for orbit data, ground station health checks and Prometheus check resolved IPs against private ranges when they dial, including redirect targets (see `pkg/netutil/safeclient.go`). Hosts an administrator lists in `--ephemeris-allowed-private-hosts` or `--prometheus-allowed-endpoint-hosts` skip that check. The gNB WebSocket does not, because gNBs usually have private addresses. Restrict it with `--remote-control-allowed-endpoint-hosts`, which is empty by default and then allows any host.
- **Namespace isolation**: Controllers enforce that provider operations stay within the CR's own namespace
- **CEL CRD validation**: Server-side validation rules (URL scheme, lat/lon range, credential requirements) without webhook infrastructure
- **Secret management**: SpaceTrack and remote-control credentials are read from Kubernetes Secrets with an uncached, per-request `get`, granted cluster-wide. The operator holds no `list` or `watch` on Secrets. With the Helm chart or kustomize it may also `create` them in its own namespace, for the key that signs the OMM cache.
- **Credential-reference authorization** (Helm chart, `credentialRefPolicy.enable`): a `ValidatingAdmissionPolicy` checking that whoever writes an `NTNCellConfig` holds `get` on the Secret its `spec.provider.remoteControl.tls.secretName` references. The operator reads that Secret with its own privilege and presents it to a CR-author-chosen endpoint, so without the check a principal who can write the CR but not read the Secret can still cause it to be used: a confused deputy (#251, ADR-0009). It runs inside kube-apiserver, so it needs no webhook and grants the operator no extra RBAC. **The chart installs it with `[Warn, Audit]`, which lets such a write through**; set `validationActions: [Deny]` to refuse it. kustomize, OLM and Nephio installs do not ship it. It complements the admin endpoint allow-list (`--remote-control-allowed-endpoint-hosts`), which constrains the destination rather than the reference.
- **Read-only filesystem**: Container runs with `readOnlyRootFilesystem: true`
- **Non-root execution**: Container runs as UID 65532 (distroless nonroot)
- **Minimal capabilities**: All Linux capabilities are dropped
- **Dependencies**: Dependabot opens version update pull requests, and a weekly Trivy job scans `main`.

## Disclosure Policy

We follow a coordinated disclosure model. After a fix is released, we will publish a security advisory on GitHub with credit to the reporter.
