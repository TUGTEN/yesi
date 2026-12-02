# Check the installed yesi CLI

Run `yesi update` to check the latest stable release of `TUGTEN/yesi`. The check is anonymous and read-only: it does not connect to `yesid`, change a pin, download an installer, or install anything. No other command makes this request. A development build reports that it has no comparable stable version without contacting GitHub.

```sh
yesi --version
yesid --version
yesi update --json
```

`update --json` writes one object to stdout even on failure. For example, with fixture metadata:

```json
{"status":"available","installed":"1.4.2","latest":"1.5.0"}
```

| Status | Exit | Meaning |
| --- | --- | --- |
| `available` | 0 | The latest stable version is strictly newer. Review the release and update your own CLI pin. |
| `current` / `ahead` | 0 | Your installed version equals / exceeds the latest stable version. |
| `development` / `no_stable_release` | 0 | No comparable installed version / no published stable candidate. `latest` is null. |
| `error` | nonzero | `2`: invalid arguments; `4`: invalid metadata or HTTP failure; `5`: timeout; `6`: network or rate-limit failure. `latest` is null. |

An error is not an up-to-date result. Retry later or inspect the [official releases page](https://github.com/TUGTEN/yesi/releases) manually. App releases and controller upgrades are independent of this command; use the [controller recovery runbook](nixos-deployment-test.md#updating-yesi-itself-a-second-acceptance-drill) for the latter.

## Explicit build metadata in Nix

`nix build .#default` builds a development package. A clean Git flake pin reports its source revision in both binaries; a source without revision metadata reports `unknown`. The builds do not read `.git` to derive a version and disable Go VCS stamping.

Only use stable metadata when packaging a reviewed release. Verify that the release tag (for example `v1.4.2`) resolves to the exact full revision of the locked yesi input, and strip the optional leading `v`. In a separate infrastructure flake, with `yesi` an immutable flake input, the same package helper builds both binaries:

```nix
pkgs.callPackage (yesi.outPath + "/nix/package.nix") {
  src = yesi.outPath;
  releaseVersion = "1.4.2"; # example; use the reviewed release tag's version
  revision = yesi.rev;
}
```

Pin and review Nixpkgs too. The helper rejects stable metadata without a full revision, but it cannot check a tag or publish a release. Do not set a stable version for an arbitrary commit. Set `services.yesi.package` to the reviewed derivation only through independent host administration.
