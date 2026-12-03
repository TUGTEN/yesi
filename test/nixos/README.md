# Offline NixOS update check

Run on a local or separately authorized Linux Nix runner:

```sh
nix build .#checks.x86_64-linux.staging-update-vm -L
# On an arm64 runner:
nix build .#checks.aarch64-linux.staging-update-vm -L
```

The VM boots `nixosModules`' service module with the real installed `yesi` and `yesid` package, fixture build metadata (`1.4.2` and a synthetic revision), and runtime-generated fixture credentials. The normal CLI runs as an unprivileged user against a TLS server inside the VM. The VM maps only `api.github.com` to loopback and passes a VM-only certificate to the CLI. The test compares the CLI and daemon versions, running daemon PID/executable, NixOS system generation, and a **synthetic** app receipt across the update request. The fake launchers cannot build or run an application. This does not test guest isolation or the operator's live controller-recovery procedure.

Do not create a real GitHub App or provision a tunnel for this check. See [evidence](../../docs/staging-evidence.md) for whether the VM has been built and run.

## Disposable notes deployment on Apple Silicon

On an M3 or later Mac with nested virtualization available and Lima 2.3.0 installed, from this checkout run:

```sh
bash test/nixos/run-local-staging.sh
```

This starts the pinned ARM64 `yesi-local` NixOS controller VM (6 vCPUs, 12 GiB RAM, 48 GiB sparse disk), with no Mac mounts or forwarded SSH agent. It requires internet access to fetch the pinned image and public Nix dependencies. The nested builder (3 vCPUs, 4 GiB RAM, 8 GiB disk) and runtime (2 vCPUs, 2 GiB RAM, 4 GiB disk plus a separately provisioned fixture volume) run with KVM required and no guest network interfaces. Source and the export cross separate read-only mounts; the builder's outgoing closure crosses a size-limited serial stream. Neither guest mounts the controller's Nix store or daemon socket.

The test runs yesi's staging controller and Linux adapters as the `yesi` service user, with a local source provider and a loopback-only `/version` route. It checks the locked build, byte-identical closure handoff, real runtime guest identity and exact active receipt before checking the app response. Set `YESI_VM_CONSOLE=1` to stream the builder console during diagnosis. Both nested VMs are terminated by the test. The outer VM is reusable:

```sh
LIMA_HOME="$HOME/.local/state/yesi-local/lima" limactl stop yesi-local
```

To test a warm upgrade and recovery instead, run:

```sh
bash test/nixos/run-local-staging.sh --upgrade-recovery
```

This mode makes three local fixture commits and archives them without `.git`. It writes a single note through a deliberately enabled, authenticated loopback fixture route, checks the migration after upgrading in the same guest, and proves the failed third build does not touch the serving guest. The test then restarts the controller process and replaces the runtime system disk using the same notes disk. Separate cases refuse a missing disk, a conflicting receipt, and an unfinished operation. Allow up to 95 minutes for the run; the per-build limit stays at 28 minutes. See the [acceptance steps](../../docs/linux-upgrades-recovery-handoff.md) and [results](../../docs/staging-evidence.md).

None of these modes enables a production launcher or public route. The x86-64 gate, the separate installed CLI check above, and live recovery remain separate. Do not point this fixture at a live server.

## Runtime-only B checkpoint replay

To iterate on runtime boot, import, readiness or reattach without rebuilding, prepare an immutable checkpoint once from a successful planned stop at B:

```sh
bash test/nixos/run-local-staging.sh --prepare-checkpoint
```

This runs A → B with the deliberate fixture write, performs the planned stop through the reattach driver, then writes `/var/lib/yesi/replay-checkpoint` inside the reusable controller VM. The checkpoint holds B's verified export and manifest, the retained notes disk, the matching stopped controller database and `guest-state.json`, plus the three fixture commits and the expected guest trace. Every file is read-only, and the checkpoint records SHA-256 fingerprints of the notes volume and stopped control database; preparation refuses to overwrite an existing checkpoint. Replay rejects symlinked or writable entries, unexpected tree entries, any generation other than 2, and any volume or control-database byte change.

Replay it on a fresh runtime system disk as often as needed:

```sh
bash test/nixos/run-local-staging.sh --replay-checkpoint
```

Each run copies the checkpoint into a private temporary directory and calls the real `Reattach` path. It requires a new boot ID with the same volume and exact B receipt, `/version` = B, one migrated note, one `002.sql`, and no build or new activation: the build trace stays absent, the artifact set is unchanged, and the guest trace ends with a single `resume`. Missing volume, conflicting receipt and mismatched export each stay blocked with `/version` 503 and no launch; the inputs are never edited to repair them. The test logs elapsed phases (checkpoint verification, private copy, controller start, reattach, readiness, planned stop) and the last completed phase on failure, then verifies the checkpoint fingerprint is unchanged. Allow up to 25 minutes for a replay and 47 minutes for preparation; the per-build limit stays at 28 minutes.

Remove the checkpoint only when deliberately replacing the fixture:

```sh
LIMA_HOME="$HOME/.local/state/yesi-local/lima" limactl shell --workdir /tmp yesi-local \
  sudo rm -rf /var/lib/yesi/replay-checkpoint
```

A replay pass is diagnostic evidence for runtime or recovery changes. It is not the installed-service milestone acceptance, and it still needs internet access for the pinned image and public Nix dependencies.
