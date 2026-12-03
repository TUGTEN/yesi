# Installed acceptance on a disposable ARM64 NixOS controller

Runs the installed staging acceptance on a native Apple Silicon Mac without a
nested NixOS VM test. One fresh, mount-free NixOS Lima VM is the controller: it
boots the real service module with the packaged `yesi`/`yesid` and the pinned
builder and runtime packages, and the installed lane's own assertions drive it.

## One command

```sh
bash test/nixos/run-installed-local.sh --quick                      # installed A only
bash test/nixos/run-installed-local.sh --full                       # A, B, failed C, restart, replacement
bash test/nixos/run-installed-local.sh --full --source <commit>     # an immutable local snapshot commit
bash test/nixos/run-installed-local.sh --dry-run                    # print the plan and fingerprint; start nothing
```

`--quick` is the default. `--dry-run` touches nothing: it prints the deadlines,
instance, snapshot tree, the blob of every guest input and the exact activation
command.

Requirements: Apple Silicon macOS, Lima 2.3.0 (`limactl`), internet access for
the locked flake nixpkgs input, the installed packages and Nix substituters,
about 12 GiB RAM and 48 GiB disk while the controller runs. Run VM lanes
serially; this runner holds `$HOME/.local/state/yesi-installed-local/run.lock`
for its own instance only.

## Reviewed snapshot only

Sources come from an immutable Git tree, never from an allowlist of loose files:

- without `--source`, tracked files must match `HEAD` and `HEAD` is used;
- with `--source <commit>`, that reviewed local snapshot commit is used and the
  worktree may be dirty.

The snapshot must contain the controller config, `lima-installed-base.nix`,
`lima-installed-entry.sh`, `installed-node.nix`, `installed-acceptance.py`,
`installed-github-fixture.py`, `installed-notes-fixture.sh` and
`installed-deliver.py`, and its copy of `run-installed-local.sh` must be the
script that is executing. The guest receives `git archive <commit>` and nothing
else. `flake.lock` always comes from that commit.

## What it does

1. Resolves and fingerprints the snapshot, then extracts its
   `test/nixos/lima-installed-controller.yaml` so the controller config also
   comes from the reviewed tree.
2. Creates the disposable `yesi-installed-local` instance in its own
   `LIMA_HOME` (pinned nixos-lima v0.2.2 aarch64 image, 6 vCPU, 12 GiB, 48 GiB,
   no mounts, no SSH agent, `nestedVirtualization` for the native KVM
   builder/runtime guests it launches).
3. Transfers the snapshot to `/tmp/yesi-installed.*` in the guest and runs
   `test/nixos/lima-installed-entry.sh <checkout> <quick|full>` as the transient
   `yesi-installed-acceptance` systemd unit with `RuntimeMaxSec`.
4. The entry evaluates the installed system from the checkout's locked flake
   nixpkgs input (`flake.inputs.nixpkgs` + `nixos/lib/eval-config.nix`) with
   `lima-installed-base.nix`, `installed-node.nix` applied to the flake packages
   `default`, `installed-builder` and `installed-runtime`, and an admin module
   that preserves the guest's own user, key, sudo and SSH host key. It then
   `nix-build`s that system and verifies the built system keeps the admin key,
   the SSH host key, the root filesystem and `yesi.service`.
5. It activates the already-built system with
   `NIXOS_INSTALL_BOOTLOADER=0 <system>/bin/switch-to-configuration test` (the
   same call `nixos-rebuild test` makes), then proves `/run/current-system`
   switched, `sshd` is active and the admin still has passwordless sudo.
6. After `yesi-fixture-setup.service` has written
   `/run/yesi-fixture/acceptance-config.json`, it runs
   `python3 test/nixos/installed-acceptance.py --local --quick|--full`.
7. The host polls the unit every 10 s, streams and then prints the guest log,
   re-checks `limactl shell sudo true`, and always stops and deletes the
   instance. Logs stay at
   `$HOME/.local/state/yesi-installed-local/logs/<utc>-<mode>.log`; a passing
   run ends with `YESI_INSTALLED_RESULT=pass` in the guest log.

## Deadlines

| Step | Limit |
| --- | --- |
| `limactl start` | 10 min |
| guest unit, `--quick` | 90 min (`RuntimeMaxSec`), 95 min host poll |
| guest unit, `--full` | 3 h 30 min (`RuntimeMaxSec`), 3 h 40 min host poll |
| stop / delete on cleanup | 3 min / 2 min |

The first run also substitutes the locked flake nixpkgs closure and the installed
builder/runtime packages inside that bound. The limits bound a stuck run; they
are not latency targets. Record measured phase times from the log instead.

## Interface owned by the installed lane

The controller imports the installed lane's node definition instead of
duplicating fixture setup:

- `test/nixos/installed-node.nix`: `{ pkgs, yesiPackage, builderPackage,
  runtimePackage } -> NixOS module` with the synthetic notes app, preprovisioned
  volume, restricted admin/observer bridges and loopback-only GitHub fixture.
- `test/nixos/installed-acceptance.py --local --quick|--full`: the single
  assertion sequence, also imported by `installed-staging-vm.nix`.
- `test/nixos/installed-github-fixture.py`, `installed-notes-fixture.sh` and
  `installed-deliver.py`, which the node module references.

The run also needs flake packages `default`, `installed-builder` and
`installed-runtime`, and a `nix/module.nix` with the `services.yesi.guests`
options. A snapshot without them fails during evaluation with the missing name.

## Boundaries

This is a local ARM64 installed-service acceptance. It is not the x86-64 KVM
gate, the installed CLI check (`staging-update-vm`), or live synthetic staging.
It uses no live host, GitHub App, tunnel, public route, credential, lock edit or
commit, and it never uses the persistent `yesi-local` controller.

## Evidence to record

Pass/fail/not run, exact command and mode, `snapshot=`/`tree=` plus the
`snapshot-file=` blobs printed at start, the pinned image digest, host
architecture and `limactl` version, guest preflight (`/dev/kvm`, nix-build, Lima
admin), phase timings and the final unit result from the log, the
`/run/current-system` and admin-access post-checks, cleanup confirmation, and the
log path.
