# Implementation handoff: dashboard first, yesi-owned guests next

> **Historical dashboard handoff.** For the next implementation session, use the [staging and CLI update handoff](staging-implementation-handoff.md).

**Start here in the existing Mac checkout.** Deliver a working private dashboard and an HTML proof report before testing on NixOS. This handoff is not a request to connect to a server. Two `openai-codex/gpt-6.1-terra` scouts completed read-only reviews (runtime seams; dashboard/evidence). Neither implemented the dashboard or the Linux runtime. [Visual baseline](review/index.html) · [Mac deployment receipts](../test/live/evidence.md) · [operational handoff](session-handoff.md).

## Resume safely

1. Check `git status --short --branch`, `git log -1` and `git worktree list`. At handoff, local `main` includes `107c308` (archive fix + real Mac evidence), ahead of public `origin/main`; the operational handoff has local changes. Start lanes from the verified **local** revision. Preserve uncommitted work; don't stash/reset, assume another checkout contains these docs, or merge old worktrees blindly.
2. No new Cloudflare login, DNS, GitHub push, secrets or live daemons are needed for dashboard development. The test connector and daemon were intentionally stopped. `*.0kv.in` stays untouched. Mac = reviewed native fixture, **no hypervisor**, no general untrusted builds. No NixOS host was selected. State such limits in every report.
3. Use [the existing control contracts](../internal/contract/control.go) and [host model](../internal/contract/model.go). The controller currently serves one configured app, not a fleet. Trace status in `internal/control/control.go`; don't add an app-list protocol to build the first screen.

## Decisions that supersede the old plan

- **yesi owns creation, supervision, restart and retirement of VMs and the deployed process.** Delegating launch to microvm.nix or process supervision to systemd is an implementation detail. Operator-owned host Nix authorizes storage, networking, images and limits once. Enrollment doesn't mean editing the host flake or rebuilding NixOS per app. Correct the conflicting ownership paragraph in `docs/implementation-plan.md` and script assumptions in `docs/go-on-nix.md`/`docs/contracts-v1.md`. Keep independent host administration and explicit data recovery authorization.
- The durable unit is **app + environment**, with stable identity, data and endpoint. A deployment selects a tested artifact by digest; receipt, generation and fresh probe distinguish current from desired. Stopping/replacing a VM never implicitly deletes data. On ambiguous operation outcome, block; don't replay a migration blindly.
- **Enforce the app contract, not yesi syntax.** A plain `flake.nix` + `flake.lock`, `packages.<target-system>.default`, tests, one unambiguous executable, `LISTEN_ADDR`, `DATA_DIR`, `/readyz`. No mandatory `yesi.lib`, custom flake output, JSON manifest or repo-owned VM definition. Host-bound secrets and policy stay outside the app. An optional exception for a real ambiguous package can wait.
- Target NixOS/KVM first; portable CLI/dashboard, typed builder/host interfaces. “Has Nix” does not establish VM isolation. One disposable build guest at a time and a warm runtime guest per active app/environment are the initial low-overhead design, not measured results. Avoid a plugin framework or choosing a VMM by conjecture.

## Execute in parallel with Terra

Use exact model **`openai-codex/gpt-6.1-terra`**. Parent owns shared types, root flake, integration, acceptance and final report. One writer per isolated worktree; if main is dirty create separate lane worktrees from local HEAD without disturbing it. Give each child the relevant handoff decisions explicitly (new worktrees may not see these docs). If Terra isn't available, report the blocker rather than silently substituting a model.

| Lane | Edit boundary | Result to return |
| --- | --- | --- |
| Dashboard renderer | New `internal/dashboard/` | Go `html/template` over `contract.AppStatus`, deterministic labeled sample states and rendering tests. No DB queries or deployment calls. |
| Local observer wiring | `cmd/yesi/` and its tests | `yesi dashboard APP --socket …/observer.sock` and clearly labeled `--demo` usable with both live services stopped. Agree on narrow status-loader/render seam with renderer first. Live requests use only the existing Status verb, bounded timeout, no admin socket required. |
| Lifecycle design + acceptance harness plan | `docs/implementation-plan.md`, `docs/go-on-nix.md`, `docs/contracts-v1.md` | Reconcile new ownership with existing Prepare/Probe/Confirm/Abort/Status/Current contract; define ensure/stop/reconcile semantics, data retention and a host-neutral conformance test matrix. No live infra. |
| Independent review | Read-only, after integration | Check provenance, exposure, negative cases and tests. Parent addresses findings, then generates final proof. |

Workers return diff/ref, commands, outputs and known gaps. Don't merge a lane on its summary alone. Keep builder/runtime implementation a subsequent slice; don't block a working dashboard on a new Linux interface.

## Dashboard acceptance: demonstrate a failure without lying about the running app

- Show app/repo, environment/URL, desired vs serving commit, artifact digest, generation, last probe + readiness, last safe build/deploy failure and failed commit, backup time **when reported**. Distinguish no observation, observed not-ready, and ready. No fabricated backup, release history, fleet health or production state. A failed C with healthy B must show both facts; a refreshed snapshot must not retain obsolete failures.
- Private read-only HTML: bind only to loopback; restrict request host and route; use a private unguessable local URL or equivalent access control. An observer socket authorizes the CLI, **not every browser**. No tunnel route, remote assets, public control port or mutation buttons. Render escaped text, reject unsafe link schemes; safe observer-error page, no secrets or raw adapter errors. Demo should never contact the daemon. Document exact start/stop commands.
- Tests: healthy, failed C/current B, current nil, `Ready=false`, absent backup/URL, distinct staging/production values, unavailable observer. Assert actual rendered fields, read-only verb and listener boundary; reject unexpected host/path/method. Run `go test -mod=vendor ./...` and fixture tests `(cd examples/notes && go test -mod=vendor ./...)`. If making protocol changes, justify and test compatibility.

## Required review artifact

Extend `docs/review/index.html` (local, works offline). Put **what changed, how to launch it, what passed, what is untested** at the top. For each claim record source (`actual`, `fixture`, `not run`), local revision, platform/time, exact reproduction command, expected/observed result. Link sanitized output or test name. Capture real browser PNGs of the **implemented dashboard**, at desktop and narrow widths, including healthy, failed desired/current healthy, and unavailable states. Show captions and relative links; keep demo labels visible. No tokens, private session URLs, key material or GitHub settings screenshots. A screenshot of the handoff report is not proof of a working dashboard. If a browser or host isn't available, say precisely which capture/test wasn't run. Open the final HTML locally, check links/images, and give the operator one command to open it.

## Follow-on NixOS milestone (needs explicit host selection)

Once dashboard is reviewed, implement a separate Linux composition alongside `cmd/yesid/serve.go` (currently Mac only). Put a bounded builder behind `contract.Builder` and a guest/process supervisor behind `contract.Host`; don't overload the trusted fixture adapter. Pin the host/guest profiles, restrict service identity and resource budgets. Evaluate app-controlled Nix only inside the disposable builder; no host Nix daemon socket, credentials, app data or unbounded host import of guest output. Define closure integrity and durable VM/process identity before writing activation code.

**Acceptance on a named, authorized host:** verify KVM as the service user; deploy A → B in the same warm runtime VM; verify exact commit/digest, readiness and data; restart yesi and recover B without duplicate activation; stop/recreate the VM without losing its volume; reject a failed build without host fallback. Record cold start, warm deploy-to-ready, idle memory per environment and peak build memory with hardware context. An integration fake can prove sequencing, not isolation or overhead. Production promotions, restore drills and multi-app scale remain separate gates.
