# yesi v1 integration contracts

Executable types live in [internal/contract](../internal/contract). The root agent owns that package, the dependency set and final state schema. Version numbers are independent: SSH JSON v1, control schema v1 (`PRAGMA user_version`), and artifact manifest v1. Refuse unsupported versions without mutating state. A fault on the far side of activation is different from a build failure.

| Actor / credential | Permitted | Not permitted |
| --- | --- | --- |
| Anonymous HTTP client | Fixture public pages and readiness, webhook request subject to verification | Read fixture records, enroll, observe private status, deploy |
| Signed GitHub App delivery | Submit an allowlisted wake-up for a separately enrolled immutable repository and installation ID | Trust URLs, code, paths, arbitrary refs or entitlement from a payload |
| Read-only GitHub installation token | Read repository metadata, protected refs, releases and source | Provision hosts, write GitHub, control activation |
| SSH observer grant | Status, bounded logs, exact build/ready waits | Enrollment, clone, shell |
| SSH admin grant | Observer actions and enrollment | Shell, host upgrades, clone via the control protocol |
| Separate clone identity | Approved per-app production-to-staging clone through the host lock (Linux milestone) | General SSH, access to copied secrets or unrelated apps |
| Trusted Mac fixture operator | Explicitly approve a fixture source tree and run dev adapters | Promote Mac artifacts or execute arbitrary repo code by granting GitHub access |
| Independent host admin | Provision and upgrade host, explicit recovery | Implicitly grant deploy access by installing a GitHub App |

## Boundaries for the Mac vertical slice

- **Ingress:** only `POST /github/webhook` is accepted, with a 1 MiB maximum raw body. Authenticate before state changes. Return 202 after durable enqueue (including dedupe), 204 for ping, 400 for malformed input, 401 for bad signatures, 422 for ineligible deliveries, 413 for oversized input, and 503 for transient or state failures. The provider interprets signatures/payloads and performs re-resolution; the controller durably records accepted delivery/job state and dedupes. Neither handler nor GitHub requests can select executable paths or upstreams.
- **Build:** caller provides an empty temporary directory to `Fetch` and owns cleanup. `Build` may only emit a safe, bounded log and a validated manifest. A Mac fixture builder pins repository identity and an explicit digest of reviewed source (or verified equivalent content identity); repo enrollment and a protected branch are insufficient. Revisions and entrypoints in a manifest are not authority. A `dev_fixture` manifest is never eligible for production.
- **Host:** serialize activation by app/env. `Current` returns the current active receipt and latest consumed generation when there is no active receipt (initially zero). A failed preparation can consume a generation; the latest attempted generation is observable via the operation receipt. `Status` returns `unknown` for missing/ambiguous receipts. Never retry unknown operations. Keep app/env/commit/digest/generation together across `Prepare`, private `Probe`, and `Confirm`; confirm only after a fresh exact match and a desired-revision check. `Abort` must not restore data. The in-process test adapter is not a runtime or persistence implementation.
- **Control:** one bounded JSON request on stdin and one JSON reply on stdout, with strict field validation and EOF. Derive grants from trusted local configuration, not request fields. `app` or canonical GitHub `repo` identifies a registered app; enrollment accepts both, and an omitted installation ID means use the single configured dev installation if available. A log cursor supports follow by issuing more bounded requests, not arbitrary execution. Wait deadlines are milliseconds and are bounded by the server. Errors use `problem.reason`, never credentials or adapter internals.
- **Readiness:** the controller consults host state and makes a fresh generation-specific probe; a database row is not proof of live health. Build success is separate from all activation outcomes.

## Lifecycle boundary: current and planned

The `Host` methods above are the current executable contract, not an implemented generic VM manager. yesi owns guest and deployed-process creation, supervision, restart and retirement; platform launch and systemd are delegated mechanisms. Operator host Nix authorizes storage, networking, images and limits once, without a per-enrollment host rebuild. Independent host administration and explicit data recovery authorization remain outside ordinary deployment.

The durable identity is app + environment, including its retained data and endpoint. A deployment selects a tested content digest; operation receipt, generation and fresh exact probe distinguish serving observation from desired state. Neither stop, replacement nor `Abort` implicitly deletes or restores data. An ambiguous result blocks; never replay a migration blindly.

Future typed **ensure**, **stop** and **reconcile** are design semantics, not current `Host` methods: ensure converges an authorized environment using its retained data and selected digest without duplicate activation; stop closes traffic and stops process/guest while retaining identity, data, endpoint and receipts; reconcile compares durable desired state with observed identity and receipts after restart, blocks on ambiguity, and requires a fresh probe before reporting healthy. They must preserve the existing prepare/probe/confirm protocol and shared lock; see the [host-neutral conformance matrix and named-host gates](implementation-plan.md#lifecycle-design-and-host-neutral-acceptance-plan). Fakes cannot prove VM isolation or overhead. NixOS/KVM is the first target; the Mac remains a reviewed native fixture only.

## Baseline validation

The lock pins Nixpkgs for Darwin and Linux and a separate Nixpkgs revision for Intel Darwin; it was seeded from an existing lock. The pinned, vendored SQLite driver uses CGO; package checks run the Go tests. Nix must still be exercised on both platforms.

The development machine is Darwin arm64 and has no `/dev/kvm` or Nix CLI. The Linux target OS, architecture, and access to `/dev/kvm` as its intended service identity are not yet verified. This baseline makes no Linux isolation claims.
