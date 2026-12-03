# First Linux staging milestone — evidence and blockers

**The read-only CLI milestone passed offline. The live staging deployment and production-controller recovery milestone is not complete.** Do not enable a real staging route with the current guest adapters. No live host, DNS, tunnel, credentials, or published release was used or changed.

- Reviewed baseline: `d7056450d968180ada2ff2e3697b0475dcb32bcb`. The dashboard source fingerprint matched [the prior receipt](review/evidence.txt). The root, notes and Python suites passed in a clean detached checkout of that SHA.
- Tested implementation: `d4b1ad3f082e2d6ef2c94f248f1f24ad1491830e`, local `main`. The implementation lanes used `openai-codex/gpt-6.1-terra` in separate worktrees. Both `flake.lock` files are unchanged (SHA-256 `b9a362ec21ad827a818690ddad753daa08ef9340d69973a11135f23237b5d6d2`). Linux Nixpkgs is pinned to `3ed67ec0a4d3c7ab4ae1f04f8ee8df07bfa506a2`; it was not realized here.
- Local platform: macOS 26.1 / arm64, Go 1.27.3, Python 3.13.2. Test timestamp: 2026-12-02 UTC.

## Gate 1 — real CLI, offline: pass

Command: `go test -mod=vendor -count=1 -v ./test/update/...`. The [subprocess suite](../test/update/update_test.go) builds fixture CLI `1.4.2`, development `0.1.0-dev`, and a normal `1.4.2` CLI, in distinct output paths. Fixture linker revision: `0123456789abcdef0123456789abcdef01234567`. A macOS network sandbox permits only loopback; the suite skips on unsupported platforms rather than risk live traffic.

| Expected | Observed |
| --- | --- |
| Strict stable comparison; one banner, trusted link and pin guidance only for an available update | Passed newer, equal, older and numeric ordering; human output matched exactly. |
| No false current result on missing, invalid or unreachable metadata | Passed 404, draft, prerelease, malformed JSON, rate limit, refused connection and a 3-second timeout. JSON was exactly one object with no stderr; each exit code matched. |
| Only the update command asks for release metadata; request has no auth; checking does not write representative local state | One GET per check fixture. Version, status/wait/unknown, invalid update, and development sent no request. The normal binary ignored the fixture URL and could not reach GitHub. Home and Git marker bytes were unchanged. |

The standalone Gate 1 run exited 0 (`5.646s` package time). An earlier integration run failed because the production build overwrote the test-tagged binary at the same path; the fix separated the paths. `go test -mod=vendor -count=1 -tags yesi_update_test ./cmd/yesi` passed. Direct Go builds with `-trimpath -buildvcs=false` reported `0.1.0-dev (revision: unknown)` by default and `1.4.2 (revision: d4b1ad3f082e2d6ef2c94f248f1f24ad1491830e)` with explicit linker flags, for **both** binaries. The dev update returned `{"status":"development","installed":"0.1.0-dev","latest":null}`.

## Gate 2 — installed CLI on disposable NixOS: not run

Next command on a Linux Nix runner: `nix build .#checks.x86_64-linux.staging-update-vm -L` (or `aarch64-linux` on arm64). See [`test/nixos`](../test/nixos/README.md). Nix is not installed on this Mac, so the flake, package and check were not evaluated or booted. The fixture is designed to compare the normal installed CLI, running daemon executable/PID, system generation and explicitly synthetic app receipt against a VM-only TLS release server. Its expected update result is `available`; it makes no assertion about guest lifecycle or actual releases.

## Gate 3 — real staging and controller recovery: not run

No named authorized NixOS/KVM host or independent admin/console recovery path was provided. There is no A/B/C deployment, live dashboard, retention result, resource measurement, running controller revision, recovery timing or actual stable-release result to record. No remote command was run. The [acceptance runbook](nixos-deployment-test.md) is the source for preflight, the protected-push checks, the verified control-DB backup and the independent Y0/Y1/broken-candidate recovery drill.

### Linux implementation gaps before Gate 3

- [`nix/builder`](../nix/builder/README.md): an offline guest-side build/check/export recipe and an adapter with size limits and a pinned launcher seam. Still needs a bootable pinned, prewarmed guest image and KVM launcher that enforces isolation, bounded streaming, disk/time limits and cancellation cleanup. The supplied recipe currently targets x86-64.
- [`nix/runtime`](../nix/runtime/README.md): a writer lease, byte-for-byte builder artifact/manifest validation, and a tested intent/receipt store seam. Still needs a guest driver/profile, guest-only closure import and verification, retained-volume provisioning, stop/recreate, real boot identity and fresh receipt reconciliation, single-writer activation and routing. The stub blocks lifecycle calls and returns HTTP 503; its driver is not invoked.
- The `serve-linux` entry point and NixOS module are wired for a non-root controller with explicit loopback origins. The controller refuses development artifacts even on cache/reconciliation paths and rejects Linux staging `--build-now`. Boot/SSH policy, app-facing tunnel and KVM access have not been exercised. `serve-dev` remains Mac-only.

Next runnable offline step: run Gate 2 on a Linux Nix runner. Independently implement/review the two guest drivers and exercise real closure transfer and fresh receipts on disposable Linux/KVM before requesting Gate 3. For Gate 3 obtain named host/arch, service identity with tested KVM, separate admin SSH and console recovery, budgets/window, and dedicated synthetic repo/App/tunnel/hostnames. No Mac tunnel repointing or wildcard DNS work.

## Other local checks

- `go test -mod=vendor -count=1 ./...`: passed on a standalone rerun. An earlier run alongside other build commands timed out in the existing Mac `internal/devhost` fixture readiness test. No source in that adapter changed.
- `(cd examples/notes && go test -mod=vendor -count=1 ./...)`, `python3 -B -m unittest discover -s test/live -p 'test_*.py'`, and `bash -n nix/builder/guest-build.sh`: passed. The Python test simulates ingress; the Bash check is syntax only.
- `go test -mod=vendor -race -count=1 ./internal/linuxhost ./internal/control`: passed. The artifact handoff test runs the real Go adapters against synthetic export bytes and detects a replaced store-root descriptor. This is not a verified Nix closure or guest test.
- `GOOS=linux GOARCH=<amd64|arm64> CGO_ENABLED=0 go build -mod=vendor -trimpath -buildvcs=false ./cmd/yesid` cross-compiled to both ELF targets. It did not build or run the Linux CGO/SQLite integration.

## Local ARM64 notes deployment — disposable, separate from Gates 2 and 3

- Baseline controller checkout and exact notes source revision: `6d7605c2b2c1f6bdcb72817d3284f70152d16241`; notes subtree `3bd3a500e921dace23780b36c6706130809dd8ec`. The controller uses that checkout plus the local fixture/adapter edits enumerated by the test script. The notes input is a separate `git archive` of the pinned revision, with no overlay. Nixpkgs stays pinned to `3ed67ec0a4d3c7ab4ae1f04f8ee8df07bfa506a2`.
- Outer VM: Apple M4 Pro / macOS 26.1; Lima 2.3.0 / Apple Virtualization.framework, nested virtualization enabled. The ARM64 NixOS Lima image is `v0.2.2`, SHA-256 `dc40482a45929e4cf86ad57425e1c6ac1b376fd81111cc93ba3c9b34e7f900b6`. No Mac file mounts or SSH agent forwarding; only the test VM's loopback SSH connection is forwarded.
- Nested KVM boot and teardown under `User=yesi`, `ProtectSystem=strict`, `ProtectHome=true`, and `DevicePolicy=closed` with `/dev/kvm rw`: **pass**. QEMU 11.1.0 used `-accel kvm -cpu host -machine virt,gic-version=3,its=off`; the empty guest booted the pinned Linux 6.18.48 kernel, emitted `YESI_KVM_GUEST_BOOTED`, and powered off normally. Evidence: `~/.local/state/yesi-local/kvm-probe-linux618.log`. The initial probe with the default ITS setting did not complete; no emulation was accepted as a substitute.
- Separate ARM64 runtime boot and volume inspection: **pass**. The runtime guest agent reported a different boot ID, the expected preprovisioned volume UUID, `receipt:null`, and `ready:false` before activation. This smoke test did not import or deploy notes. Evidence: `~/.local/state/yesi-local/runtime-volume-probe.log`.
- Repeatable command: `bash test/nixos/run-local-staging.sh`. An early launch failed with a read-only guest store; the fixture now uses a guest-private writable overlay. The next run (`YESI_VM_CONSOLE=1 bash test/nixos/run-local-staging.sh`, `~/.local/state/yesi-local/notes-v3.log`) evaluated the locked notes flake and entered its app build inside the nested guest, but powered down around the 20-minute guest service deadline without a complete export. Local end-to-end check: **fail** for that run. Same-commit runtime import, exact receipt, and `/version`: **not run**. The next run uses `YESI_VM_CONSOLE=1` with guest build-progress logging and a 26-minute guest / 28-minute builder deadline.
- Diagnostic retry (`~/.local/state/yesi-local/notes-v4.log`): **pass** in 121.00 s. The builder completed `nix flake check`, exported `/nix/store/0kaxncqz3rr2lilqan7f3x9fk8ha3d05-notes-fixture-1`, and exited before runtime activation. The runtime boot ID was `9c825286-f620-41ed-b4ff-9184fa6d2fa1`; it had the expected provisioned volume and verified the imported closure internally. The controller did not have the app store root. Private `/version` returned the expected full commit; active receipt: `job-1`, generation `1`, digest `sha256:73a6b1ff353fc456a50b2e632637c3a2c79e5c4de9cce5eae69f0e6a164b9e4c`.
- Unmodified repeat command (`~/.local/state/yesi-local/notes-repeat.log`): **pass** in 143.91 s, exit 0. It produced the same digest on a new builder run and served the same commit from a new runtime boot (`bc15045c-3d24-4fd7-b311-708280e30cf3`) with a fresh fixture volume, generation `1`, and matching receipt. Both nested guests were gone after the test.
- Warm A/B/C rollout, retained-volume restart/reconciliation, x86-64, and the separate installed-CLI NixOS check: **not run** in this local experiment. No live server, GitHub credential, DNS record, or tunnel was used.
- Targeted `go test -mod=vendor -count=1 ./internal/linuxhost ./internal/control`: **pass** on both macOS and the ARM64 controller VM. The broad macOS suite hit the existing `internal/devhost` readiness timeout while the VM build was running; that package passed on an isolated rerun. Shell syntax and `git diff --check`: **pass**.

## Local ARM64 notes upgrade and recovery — disposable

**Commands** on the existing `yesi-local` instance, 2026-12-03 UTC:

```sh
bash test/nixos/run-local-staging.sh
bash test/nixos/run-local-staging.sh --upgrade-recovery
```

- **Controller/source:** `6d7605c2b2c1f6bdcb72817d3284f70152d16241` plus the local overlay enumerated in [`run-local-staging.sh`](../test/nixos/run-local-staging.sh). The overlay contains `flake.nix`, `nix/builder/{guest-build.sh,profile.nix}`, `internal/linuxhost/{host,driver,intent_store,recovery}.go`, `test/nixos/{local-building-vm.nix,local-runtime-vm.nix,local-runtime.sh}`, and the four `local_*_linux_test.go` files. Git hash of the ordered file blob IDs (including `run-local-staging.sh` last): `e15711a1d2a90bb43ee8e54b9f8b6a871766ac1d` for the first console retry. No unrelated local changes were transferred. The quick check still uses the unmodified pinned notes archive.
- **Image pins:** Lima ARM64 NixOS `v0.2.2`, SHA-256 `dc40482a45929e4cf86ad57425e1c6ac1b376fd81111cc93ba3c9b34e7f900b6`; Nixpkgs `3ed67ec0a4d3c7ab4ae1f04f8ee8df07bfa506a2`; both lock files unchanged. Realized nested VM launchers: `/nix/store/xgdsrsqh8x8ryn6afg46sww8q0mbd2sk-run-nixos-vm` (builder), `/nix/store/hd3qv6i3lf3vrgwzlggnk1faclx5921i-run-nixos-vm` (runtime). Both modes used the restricted `yesi` service, nested KVM, and no nested guest NICs.
- **First console retry fixture commits:** A `04a70b880eafd9042f9934b05cb1698af0446e28`; B `df77d8faee91c24ca6067025175c8ca69dbb3d15`; C `ef7608527deb8deab7ec7b43973c6f731b6a4105`. A enables the authenticated fixture write and omits the example seed row only in the temporary repo. B and C independently branch from A. Only archives are transferred.
- **Quick check: pass.** The baseline before edits passed in 178.29 s; the repeat after the controller/runtime changes passed in 141.34 s. The same pinned version and generation-1 digest were observed (`job-1`, `sha256:73a6b1ff353fc456a50b2e632637c3a2c79e5c4de9cce5eae69f0e6a164b9e4c`).
- **Early upgrade attempts: fail.** One fixture request included an invalid environment on `wait_build`. The next activated A and wrote the note, but correctly failed the one-row assertion because the example's pinned `001.sql` also seeds an unrelated row. The upgrade snapshots now omit only that seed; the quick check does not.
- **Logs:** [sanitized fixture output](review/linux-notes-recovery.log). A subsequent run was stopped before A exported while investigating a slow builder; systemd acknowledged the stop, but the acceptance test did not pass.
- **First console retry: fail at runtime resume.** A and B passed, C reported `failure_test.go:3: fixture build failure` from inside the guest and left B untouched, and controller PID `30570` → `30779` recovered B without restarting its writer. The planned stop reaped the VM and returned 503. A fresh guest booted and matched the retained receipt, but the guest resume command exceeded its two-minute limit. No successful reattach was recorded; the negative cases were **not run** on this attempt. The next run traces fresh-store import and allows a separate five-minute resume bound.
- **Second console retry: stopped during B's build.** A passed. Guest progress showed the SQLite assembler still using CPU more than 13 minutes after it started, with no B export. The upgrade fixture now builds SQLite with `CGO_CFLAGS=-O1 -g0` (`-O0` failed the guest toolchain's `_FORTIFY_SOURCE` requirement); this affects only its temporary snapshots, not the pinned dependencies, CGO linkage, test command, or quick check.
- **First `-O1 -g0` run: fail at B readiness.** Both exports completed and A served its note. Runtime guest-agent inspections timed out after B's candidate start. The next run synchronizes each new guest-agent connection and waits for the guest writer to answer before completing prepare/resume; the host still makes an independent fresh readiness check.

### Completed acceptance run — pass

`YESI_VM_CONSOLE=1 bash test/nixos/run-local-staging.sh --upgrade-recovery` exited 0 in 788.29 s. The base controller revision and lock files are as above. Final overlay blob-list hash: `aa1249b5bcdfb7a2a68a76010e74e991744aca48`. Builder launcher unchanged; final runtime launcher `/nix/store/xbi1qmi4jyvq98hv2ql4nzv9akqw4134-run-nixos-vm` includes the guest-agent synchronization and readiness changes. The exact final fixture commits and active receipts were:

| Fixture | Commit (`/version` if active) | Operation, generation, exported digest |
| --- | --- | --- |
| A | `19a65eede9d5a43ad75b1f619a379ab1a11e85c8` | `job-1`, 1, `sha256:e508dbfa16f6cba3f321930ad5d9ae47d43d0172efecd975243ea116c0fa9a75` |
| B | `4004c35640844e330fcd07eef6504f8d4f1f6b9c` | `job-2`, 2, `sha256:0ef3250c3c751c46c401d76730777c159eb902619e4a5b6170c77ddb45cefac6` |
| C | `648632da6662ff7fdefb6e183b59ae793d8092df` | No export published and no runtime operation started. |

Volume UUID throughout the positive path: `db78badf-7fe7-402b-8cb0-48ccdb29db3e`. Original boot: `bea8b202-ed26-4196-9a85-3ba5b59e00a9`. Replacement boot: `cc9bfbe0-520e-4e36-93c7-89eee639b578`.

| Step | Result | Observation |
| --- | --- | --- |
| A: first activation and write | **Pass** | Fresh builder exited before A ran. Original boot, writer PID `704`, exact A receipt and one row `local recovery note`. An unauthenticated write was rejected. |
| B: warm upgrade | **Pass** | Same boot and disk; trace records PID `704` gone before PID `1117` started. Exact B receipt, one row `local recovery note migrated`, and read-only SQLite count of `002.sql` was 1. One new build and activation. |
| C: failed build | **Pass** | Exact guest output `failure_test.go:3: fixture build failure`; `wait_build` returned `build_failed`. Builder reaped and publication unchanged. Desired C, but B's boot, PID, receipt, `/version`, and single migrated note were unchanged. No activation. |
| Restart controller | **Pass** | Controller PID `35965` → `36157`, writer lease released then reacquired. Fresh observation matched the same B boot, writer PID, receipt, and note before serving. No build, activation, or writer restart. |
| Planned stop and replacement | **Pass** | Old VM was reaped and route returned 503. The replacement boot imported and verified B's existing export on its fresh system disk and started writer PID `706` using the same notes disk and exact B receipt. `/version` and the single migrated note returned; `002.sql` count still 1. No build or new activation. |
| Missing disk | **Pass** | Blocked, route 503, no disk created, no VM launched, no build or activation. |
| Conflicting receipt | **Pass** | Blocked, route 503. Replacement inspected the isolated bad receipt without overwriting it or starting a writer. No build or activation. |
| Unfinished operation | **Pass** | Blocked, route 503, controller job marked as requiring inspection. No boot request, no change to disk bytes, no retry, build, or activation. |

The test verified three reaped builders, two activations, one resume-only writer start, and release of all controller writer leases. See the [sanitized acceptance log](review/linux-notes-recovery.log).

The first quick rerun on the final overlay exported the same pinned digest, but the runtime boot timed out before its guest agent answered (**fail** for that attempt). The full upgrade run above used the same pinned runtime and passed its fresh boots.
A second quiet try was stopped during a slow build. `YESI_VM_CONSOLE=1 bash test/nixos/run-local-staging.sh` on the final overlay then **passed** in 159.61 s, exit 0. The independently inspected quick-check boot was `e111b8c3-4933-475f-aeb7-2362670f8c87`; the exact pinned commit, `job-1`, generation 1, and original digest matched. These runs demonstrate the scenario, not repeatable KVM timing. Final cleanup found no nested QEMU, controller test process, staging unit, fixture checkout, or runner lock. The outer `yesi-local` VM was left running for reuse.

`go test ./...`, `(cd examples/notes && go test ./...)`, `go test -race ./internal/linuxhost ./internal/control`, shell syntax, and `git diff --check` also passed.

The x86-64 KVM gate, installed-CLI NixOS gate, and live staging/production-controller recovery were **not run**.
