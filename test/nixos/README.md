# Offline NixOS update check

Run on a local or separately authorized Linux Nix runner:

```sh
nix build .#checks.x86_64-linux.staging-update-vm -L
# On an arm64 runner:
nix build .#checks.aarch64-linux.staging-update-vm -L
```

The VM boots `nixosModules`' service module with the real installed `yesi` and `yesid` package, fixture build metadata (`1.4.2` and a synthetic revision), and runtime-generated fixture credentials. The normal CLI runs as an unprivileged user against a TLS server inside the VM. The VM maps only `api.github.com` to loopback and passes a VM-only certificate to the CLI. The test compares the CLI and daemon versions, running daemon PID/executable, NixOS system generation, and a **synthetic** app receipt across the update request. The fake launchers cannot build or run an application. This does not test guest isolation or the operator's live controller-recovery procedure.

Do not create a real GitHub App or provision a tunnel for this check. See [evidence](../../docs/staging-evidence.md) for whether the VM has been built and run.
