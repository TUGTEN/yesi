# Next session: ship the first Linux staging milestone

> See the [implementation evidence and remaining gates](staging-evidence.md) before resuming. This handoff describes the original scope.

**Start in the existing Mac checkout.** Deliver two independent changes: `yesi update` tells the operator when a newer CLI is available; a protected app push deploys synthetic notes to NixOS staging. Prove that checking for an update changes nothing, and that an administrator can replace a broken controller even when `yesid` is down. This is implementation approval, **not** permission to publish a release, use credentials, change DNS or deploy to an unnamed server.

## 1. Save the starting point before splitting the work

At handoff, local `main` is `16f0497`, two commits ahead of its `origin/main` tracking ref. The dashboard source, tests, screenshots, lifecycle notes and this handoff are partly untracked. New worktrees at `HEAD` will **not** contain them. Check `git status --short --branch`, `git log -3 --oneline` and `git worktree list`. Review the intended files, including untracked files, against the [dashboard proof](review/evidence.txt). Run from the repo root:

```sh
go test -mod=vendor ./...
(cd examples/notes && go test -mod=vendor ./...)
python3 -B -m unittest discover -s test/live -p 'test_*.py'
```

Record a reviewed local baseline commit including the intended dashboard and docs, verify it in a clean checkout, then branch all workers from that SHA. Preserve unrelated work; leave old lane worktrees alone. The [real Mac receipts](../test/live/evidence.md) are the starting evidence. They are neither a Linux test nor a live dashboard test.

## 2. Agree on the update behavior before writing parallel code

- `yesi update` compares the **installed local CLI** to the latest published stable release of **`TUGTEN/yesi`**, not to an app release, Git branch or remote daemon. In human mode print one banner only for a strictly newer stable version, e.g. `yesi 1.5.0 is available (installed: 1.4.2)`. Include a trusted release-page link and tell the operator to update their CLI pin. Never download or execute an installer. Other commands do not perform this check.
- Use a bounded anonymous HTTPS request to the fixed GitHub release source; validate the tag as a version, not displayable remote text. Compare semantic versions (`1.10.0 > 1.9.0`), ignore draft/prerelease candidates. No comparable dev version or no stable release → say so, no banner. Malformed metadata, rate limits, timeout or unreachable service → “could not check”, nonzero; never claim up to date on error.
- `yesi update --json` writes one object to stdout on success **and** error, with no banner, ANSI or progress text. Suggested result fields: `status`, `installed`, `latest` (null when unknown); distinguish `available`, `current`, `ahead`, `development`, `no_stable_release` and `error`. Valid completed check, including `available`, exits 0; invalid arguments and check failures are nonzero using the existing CLI exit conventions. Freeze exact fixtures, exit codes and a test-only release-service injection point before dispatch. No new SSH/control verb or change to its v1 reply format.
- Both binaries need reproducible version and revision information (`yesi --version`, `yesid --version`). Define how a reviewed release tag maps to the version **inside** a Nix-built binary: pinned source and explicit build metadata, no dependency on a `.git` directory or network during build. Untagged builds must not masquerade as stable. `0.1.0-dev` currently printed by `yesid` is not proof of the running revision.

## 3. Run independent work in parallel

Use a worktree per writer and the requested `openai-codex/gpt-6.1-terra` model for delegated lanes. If unavailable, report it. The integrator owns shared contracts, root flake/lock, dependencies, schema, dispatch edits in both `main.go` files and final merges. First publish a short common interface for build metadata, release-source testing, closure transfer and guest identity/receipts. Keep the app contract a plain locked flake; see the [existing contracts](contracts-v1.md) and [host test matrix](implementation-plan.md#lifecycle-design-and-host-neutral-acceptance-plan).

| Parallel lane | Owns | Result to integrate |
| --- | --- | --- |
| CLI check | New update handler in `cmd/yesi/` and release reader/comparison tests | Implements the agreed behavior without a daemon, SSH key or Git checkout. Integrator wires command dispatch. |
| Version and package | New build-info package and Nix packaging helper | Same version/revision in the CLI and daemon from a pinned build; explicit dev fallback. Return the root-flake and dispatch wiring to the integrator. No public tag needed for tests. |
| Independent CLI test | New `test/update/` | Subprocess tests for the actual built CLI and a local release server (gate 1 below). Develop from the agreed interface, not by importing the handler. |
| Linux builder | New Linux adapter under `internal/build/` and builder profile under `nix/builder/` | One disposable guest evaluates/tests the locked app, exports a bounded, verified Linux closure including CGO dependencies. No host build fallback, writable host store, credentials, or app volumes. Test limits, failed checks and guest cleanup. |
| Linux runtime | New Linux host adapter and `nix/runtime/` profile | One warm guest per app/environment; persistent volume, immutable releases, receipt-bound probes, single writer. Implement stop/recreate and restart reconciliation; block on conflicting receipts or missing data. Neither stop nor abort restores data. |
| NixOS service and VM test | New Linux service/config files in `cmd/yesid/`, NixOS module and `test/nixos/` | Privately compose the adapters behind the existing interfaces. Non-root service, persistent state, fixed SSH roles, runtime-only secrets, explicit tunnel routes. Keep `serve-dev` Mac-only. Build a disposable NixOS VM test; agree with integrator on flake exports. |

Builder, runtime and service workers may start against typed fakes; integrate only after testing the real handoff of a digest-bound closure and operation receipt. No privileged import of guest output into the host store. Enforce `linux_guest` on the Linux path even if a `dev_fixture` otherwise matches. Operator-owned infra pins host policy once; yesi owns VM/process lifecycle. Enrollment must not require a host rebuild. Each worker returns a commit, commands run, observed results, and remaining gaps. Integrate and test the CLI/package first without waiting for a host.

## 4. Run three distinct end-to-end tests

| Gate | How to run it / what counts |
| --- | --- |
| **1 — Real CLI, offline** | Run the new subprocess suite with `go test -mod=vendor -count=1 ./test/update/...`. Build a known-version CLI, run it with a temporary home and no credentials, capture both streams/exit code and the fixture server's request log. Test newer/equal/older, numeric ordering, no stable release, prerelease/draft, dev build, malformed response, outage and timeout. Check banner count and JSON parsing; exercise ordinary commands and prove they send **zero** release requests. No real GitHub traffic in the suite. |
| **2 — Installed CLI on disposable NixOS** | Expose a named flake check (proposed `checks.<system>.staging-update-vm`) and document the exact `nix build .#checks.<system>.staging-update-vm -L` invocation for the Linux runner. Boot the module and run its **installed** CLI as an unprivileged user against controlled release metadata. Compare version output, host generation, daemon executable and app receipt before/after; all except the check result stay unchanged. Label any fixture app receipt. If using local TLS/routing, confine the test CA and routing to the VM. This gate tests packaging and read-only behavior, not real guest isolation. |
| **3 — Real staging and controller recovery** | **Wait for a named, authorized host.** Use the [deployment runbook](nixos-deployment-test.md) for preflight, A → B → failed C, isolation, live dashboard, reconnect/reboot and volume retention. Check the real release source; record the actual result, not an invented newer release. Then follow the runbook's separate Y0 → Y1 → broken-candidate recovery drill. Only independent admin SSH applies a reviewed yesi pin in the **separate host-infrastructure lockfile**. Verify B's data, digest and generation across the controller upgrade; verify CLI compatibility and no duplicate activation. Verify a consistent control-DB backup before switching. A host generation rollback does not revert SQLite; incompatible state needs explicit recovery. |

Before gate 3 obtain host/arch, service identity with tested KVM access, admin SSH and console recovery, permitted resource limits, maintenance/reboot window, and dedicated synthetic repo/App, tunnel and hostnames. No host or recovery path → stop before live actions; continue offline work. Do not repoint the Mac tunnel or touch wildcard DNS. Consult the operator before any remote publication or infrastructure change.

## 5. Hand back evidence, not just merged branches

Record each gate as **pass / fail / not run**, with tested SHA/pins, platform, exact command, expected vs observed result, and a sanitized evidence path. Include build/boot/ready timings and memory for the real hardware, and the actual store paths or revisions for the recovery drill. No secrets or private dashboard URLs. A green Mac suite or VM fixture cannot close gate 3. If blocked, name the missing input and the next runnable step.

**Deferred:** production app releases/promotion, production-to-staging data copying, off-host app-data restore and multi-app capacity. The controller backup/rollback drill on synthetic staging is **included**. Do not turn the update banner into a self-updater.
