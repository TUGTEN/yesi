# Local acceptance: notes upgrades and recovery

**Goal:** In the existing disposable `yesi-local` NixOS VM, prove that yesi can upgrade notes without losing its data, survive a failed build, and recover after restarting yesi and replacing the serving VM. One owner runs the whole test and records the result. No live server, GitHub credentials, tunnel, DNS, or push. The installed CLI check and the x86-64 KVM check stay separate.

## Start here

Work in `/Users/tug/PPRO/yesi`. Run `git status --short --branch` and `git log -3 --oneline`. The first-activation implementation was tested on top of `6d7605c` **with local edits and new files**. Preserve them; a fresh checkout of that commit alone does not contain the test. Leave the old worktrees alone.

Run the known-good check before making changes:

```sh
bash test/nixos/run-local-staging.sh
```

That test proves first activation only. For the complete sequence below, run:

```sh
bash test/nixos/run-local-staging.sh --upgrade-recovery
```

See [staging evidence](staging-evidence.md) for the observed results of both modes.

## One acceptance run

Keep the real yesi builder, controller, and runtime adapters. Use only local snapshots and a loopback route. Start with a failing test at the first missing step and extend it in this order:

| Step | What must be true before moving on |
| --- | --- |
| **A: build, deploy, and write one note** | A is active at generation 1. Write `local recovery note` through the running app. `/notes` returns exactly one row, `/version` returns A, and the active receipt matches A's exported digest. Record the serving guest's boot ID, disk identity, and app process ID. |
| **B: upgrade in the same serving guest** | The boot ID and disk identity stay the same. The previous app process stops before the new one opens the database. `/version` returns B; `/notes` returns exactly `local recovery note migrated`. The active receipt has a new operation ID, B's different digest, and generation 2. Inspect SQLite read-only inside the guest: `002.sql` is recorded once. Brief downtime while switching is acceptable; an unconfirmed build must never be routed. |
| **C: fail the build** | C fails its intentional test inside the builder. No C artifact is published, no runtime operation starts, and the failed builder is gone. B's process, boot ID, active receipt, `/version`, and note are unchanged. Check C through `wait_build` (`build_failed`) and B through the current status and HTTP routes. Do not use `wait_ready(B)` here: C can be the desired version while B is still serving. |
| **Restart yesi only** | Actually stop and start the controller test process. Keep the serving VM running and reuse the controller database, artifact files, and runtime state. Before routing, the new process checks the live guest and exact B receipt. The controller PID changes; the serving guest boot ID, notes process, receipt, and note do not. No new build, activation, or migration. |
| **Stop and replace the serving guest** | Stop it on purpose and check the route returns 503 while it is down. Boot a fresh guest system disk with the **same** retained notes disk. The guest boot ID changes, the disk identity and exact B receipt do not. Reimport and verify B in the new guest if its store is fresh; don't rebuild or activate a new generation. After a fresh check of the running process and receipt, `/version` and the note return as before. The migration is still recorded once and the note has only one ` migrated` suffix. |
| **Refuse bad recovery inputs** | In isolated negative cases, present a missing disk, a disk with a conflicting receipt, and a controller record with an unfinished operation. The route stays 503; yesi reports the block and does not initialize a disk, overwrite a receipt, restore data, or automatically retry the unfinished operation. Assert no new build or activation happened. |

Capture the exact failure text (`fixture build failure`) from inside C's builder; a timeout or VM launch failure doesn't count. For recovery, compare process IDs only within the same boot. Keep a small trace of builds, activations, and app starts so the test can distinguish restarting B's process from activating B again.

## Original implementation plan

1. **Make three local snapshots.** Start from the tested notes tree. The app currently only reads `/notes`, so add a deliberately enabled fixture-only write path through the app itself. Keep it off by default, authenticated, and reachable only through the private fixture. Use that common tree as the new A for this test; leave the existing first-deploy pin alone. Branch B and C independently from that A using [`variants/apply.sh`](../examples/notes/variants/apply.sh): `B` adds `002.sql`, and `failing-test` adds the intentional failure. Make and record real local commits in a temporary fixture repo. Transfer exact archives only, never `.git`, and don't push. Teach the local provider in [`local_staging_linux_test.go`](../test/nixos/local_staging_linux_test.go) to select and fetch each exact revision and drive the existing enqueue path.
2. **Add a warm switch, not a second writer.** Extend [`internal/linuxhost/driver.go`](../internal/linuxhost/driver.go) and the fixture driver and guest script ([Go](../test/nixos/local_runtime_linux_test.go), [shell](../test/nixos/local-runtime.sh)). They currently reject a second generation. Check the old receipt and expected generation; persist the intended change before touching the app. Keep the last confirmed receipt distinct from the pending candidate. Verify B's export inside the guest, close routing for the switch, stop A, and start B on the same disk. Open the route only after a fresh check ties B's actual running binary to the exact operation, commit, digest, and generation. If the switch becomes ambiguous, block instead of guessing or starting A against a possibly migrated database. Test C without touching B's runtime.
3. **Give the test separate control over the two lifetimes.** Have the test harness own QEMU, the preprovisioned notes disk, and cleanup. Run the controller in a separate fixture process inside the same restricted service, with a private local connection to inspect/control the existing guest. Today closing `linuxhost.Host` closes the fixture driver and kills QEMU; separate detaching the controller from stopping the VM. Keep the writer lock and prove the replacement controller acquires it after the old process is gone. Reopen the same state from disk rather than reusing in-memory objects. Don't add a production launcher or a new public control command.
4. **Allow only a deliberate disk reattach.** Use the [existing intent/receipt store](../internal/linuxhost/intent_store.go) as the starting point. Persist a planned stop before stopping the writer and record that the old VM is gone before permitting a new boot. Verify the authorized preprovisioned disk and its exact prior receipt before starting notes on the replacement. Keep the existing refusal for unexpected boot changes, wrong disks, or incomplete actions. A successful planned reattach records the new boot ID, not a new B activation. Keep the app data and guest receipt on the retained disk; keep authority to boot and the expected receipt on the controller side. Never format or replace the disk on a recovery path.
5. **Run and record the whole sequence.** Reuse [`run-local-staging.sh`](../test/nixos/run-local-staging.sh), pinned guest images, service restrictions, and cleanup. Keep both nested guests off the network, use fresh builders with no app disk, and don't mount the controller's store or daemon socket in either guest. Keep per-build limits and allow a bounded total time for three sequential builds and two restarts; the current total timeout is sized for one build. Assert that all guests and writer locks are gone at the end, including on failure. Repeat the original first-activation command and the new mode.

## Evidence to leave behind

Append to [staging-evidence.md](staging-evidence.md): the exact commands, controller revision and any local overlay, fixture commit IDs, image pins, and a path to sanitized logs. For each step log the observed version and note, the guest boot and disk IDs, the operation ID, digest and generation, and whether a build or activation ran. Record **pass**, **fail**, or **not run**, including the three negative cases. A Go unit test or an HTTP 200 alone doesn't close the task. This proves the disposable setup only; it doesn't approve a live deployment or recovery from a broken production controller.
