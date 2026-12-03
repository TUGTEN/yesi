# Installed notes/staging guests (disposable Linux only)

The default NixOS module does not authorize a runtime volume. A configured launcher path alone is not authorization. See [staging evidence](staging-evidence.md#installed-service-implementation-session--2026-12-03-utc) for which gates have actually run. Do not use the disposable acceptance node on a live system: it provisions synthetic data and a loopback GitHub fixture.

## Run the check

On a native Linux Nix runner with nested KVM available to the test node, from a **reviewed snapshot including new files**:

```sh
nix build --no-write-lock-file -L .#checks.aarch64-linux.installed-staging-quick
nix build --no-write-lock-file -L .#checks.aarch64-linux.installed-staging-full
```

Use the runner's native architecture in the check attribute. No TCG substitution. On a nested-KVM-capable Apple Silicon Mac, the [Lima runner](../test/nixos/lima-installed-README.md) instead makes a disposable ARM64 NixOS VM **the controller**. From a clean reviewed snapshot use `bash test/nixos/run-installed-local.sh --quick` (or `--full`). The installed package, service units, GitHub fixture and assertions are shared with the NixOS check. `run-local-staging.sh --replay-checkpoint` is a different diagnostic: it exercises the test controller, not the installed service.

For a fast **missing-launcher** regression only: on disposable NixOS with `systemd-nspawn`, run `sudo bash test/nixos/container-installed.sh --source "$PWD"` from a reviewed immutable checkout (`--target x86_64-linux` on x86). It exercises enrollment, signed delivery and a build failure using intentionally absent launchers. It neither boots a guest nor exercises the operator's SSH path. Do not count its 503 assertion as an installed deployment pass.
## Authority and lifecycle

`services.yesi.guests.enable` is opt-in. The module fixes the guest images, builder executable, resource limits and private supervisor socket. It binds the single `notes` staging environment to a numeric `repositoryID`, existing `volumePath` in `/var/lib/yesi-volumes`, and exact ext4 `volumeID`. The operator provisions the raw disk (private regular file, owned by `yesi`); neither service creates or formats a missing disk. `services.yesi.guests.fixturePasswordFile` is optional and contains only a synthetic notes password, never an API credential. Only explicitly authorized fixture writes are enabled. The [acceptance module](../test/nixos/installed-node.nix) demonstrates this policy using no live credentials.

In enabled mode, **omit** `builder_launcher` and `runtime_launcher` from the private daemon JSON. Set `state_dir` to `/var/lib/yesi` and `repository.id` to the authorized ID. Conflicting or partial settings fail startup. The two loopback routes, App key/secret files, and SSH grants are unchanged. In disabled mode retain the existing JSON configuration with explicit disabled launchers (the CLI update check uses `/bin/false` from a pinned package).

- The [builder](../nix/builder/README.md) boots a disposable guest; the app source and Nix checks never run on the controller. A tested export and manifest are handed to a separate runtime.
- `yesi-runtime.service` owns QEMU independently of `yesi.service`. Controller restart detaches; it does **not** start another writer. App HTTP forwarding requires a fresh matching boot, volume and receipt. The supervisor accepts typed requests over `/run/yesi-runtime/control.sock`, not shell commands. See [runtime contract](../nix/runtime/README.md).
- With no queued, blocked or active operation, a local operator can run `yesid runtime-stop --state-dir /var/lib/yesi`, then `yesid runtime-reattach --state-dir /var/lib/yesi`. These commands use the private `maintenance.sock`, **not** an SSH grant. They neither take a disk path nor select a commit. A planned stop makes the route unavailable; reattach verifies the stopped generation's existing export and receipt before resuming it. Neither command repairs state. An ambiguous outcome is a block, not permission to retry or edit receipts.

A passing ARM fixture is not an x86 deployment, controller upgrade, backup/restore test, or demonstration of safe reboot on a live host.
