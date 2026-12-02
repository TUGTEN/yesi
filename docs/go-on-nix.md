# Go on Nix for yesi

## Server: target NixOS/KVM first

NixOS/KVM is the first target; verify `/dev/kvm` as the intended service account on a named, authorized host. [microvm.nix](https://microvm-nix.github.io/microvm.nix/) is a possible launch mechanism, not a VMM decision or evidence of isolation. Having Nix alone does not establish VM isolation. `systemd-nspawn` shares the host kernel and is not the preferred boundary when VM isolation is required. The initial design uses one disposable builder at a time and one warm runtime guest per active app/environment; this is not a measurement. Measure idle RAM with both staging and production running. You can stop staging when it is unused if staging does not need to stay online.

Keep two distinct flake roles:

- **Infrastructure flake:** provision the host, Cloudflare Tunnel, yesi and authorized builder/runtime profiles, storage, networking, images and limits once. yesi creates, supervises, restarts and retires guests and their deployed processes within that policy; enrollment requires no host flake edit or NixOS rebuild. Each guest has its own non-root service, secrets, private endpoint and [persistent block volume](https://microvm-nix.github.io/microvm.nix/shares.html). Pin Nixpkgs, yesi and the selected launch mechanism. Do not share the host Nix daemon socket or writable store with any guest.
- **App flake:** the single recipe for development, build and tests. The server evaluates it only in the disposable build VM; it cannot provision the host or decide who deploys. See the [v1 spec](implementation-plan.md) for the complete contract.

### What happens on a push

1. The controller fetches the protected GitHub ref and exports the exact commit without Git credentials or metadata.
2. Build and test the source's locked flake in a disposable build VM **on the server**. Prewarm the guest image and trusted pinned inputs. Vendored Go dependencies avoid a module-network fetch. No secrets, app data or host Nix socket enter the builder.
3. Record the package/closure digest and deliver it to staging; check that the requested generation is ready. A published GitHub Release deploys that exact previously healthy Linux artifact to production without rebuilding.

Keep the app VMs running across releases. yesi selects the tested artifact digest and directs installation into a protected guest release directory and process restart; guest systemd may implement supervision without owning the lifecycle decision. The app must not be able to rewrite installed releases. This keeps app guest boot time out of the deploy path; it does not promise zero downtime for a single SQLite writer. Pin the runtime policy in the infra flake and do not fall back to a host build if the build VM fails to start.

## App: one Go module at the repository root

```text
notes/
  go.mod
  go.sum                          # if generated
  flake.nix
  flake.lock
  cmd/notes/main.go                # entrypoint and configuration wiring
  internal/httpapp/               # handlers, templates, embedded assets
  internal/store/                 # SQLite queries and storage
    migrations/                   # SQL, optionally embedded by the store package
  vendor/                         # if choosing offline builds
```

`internal/` and the subpackages are optional; don't create empty layers in a tiny app. Keep `main` thin, use `go:embed` for files that should ship with the binary, and store the database and uploads under the runtime `DATA_DIR`, not in the checkout. Read the listen address from `LISTEN_ADDR` and implement the readiness endpoint `/readyz`. No `yesi.lib`, custom flake output, JSON manifest or repository-owned VM definition is required. Keep host-bound secrets and live data out of the app repository and the Nix store.

### Example app flake

This is for a pure-Go `./cmd/notes` service. The same Nixpkgs input supplies Go to the development shell and package build. Keep the `go` requirement in `go.mod` compatible with the Go package from this flake's locked Nixpkgs.

```nix
{
  description = "Notes Go app";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { nixpkgs, ... }:
    let
      eachSystem = nixpkgs.lib.genAttrs [
        "aarch64-darwin" "x86_64-darwin" "aarch64-linux" "x86_64-linux"
      ];
    in
    {
      devShells = eachSystem (system:
        let pkgs = nixpkgs.legacyPackages.${system}; in {
          default = pkgs.mkShell {
            packages = [ pkgs.go ];
            GOTOOLCHAIN = "local";
          };
        });

      packages = eachSystem (system:
        let pkgs = nixpkgs.legacyPackages.${system}; in {
          default = pkgs.buildGoModule {
            pname = "notes";
            version = "0.1.0";
            src = ./.;
            subPackages = [ "cmd/notes" ];
            vendorHash = null;
            env.CGO_ENABLED = "0";
          };
        });
    };
}
```

- `nix develop` opens the pinned shell. Run `go test ./...` there. `nix build` builds for the machine running Nix by default: on a Mac it produces a macOS binary, not the artifact yesi deploys. Commit `flake.lock` and track the source files in Git so local flakes see them.
- In [`buildGoModule`](https://nixos.org/manual/nixpkgs/stable/#sec-language-go), `vendorHash = null` means either the app has no external modules or they are already vendored. For offline builds run `go mod tidy` and `go mod vendor` when dependencies change, then commit `go.mod`, `go.sum` and `vendor/`. If you don't want vendored source in Git, set `vendorHash = pkgs.lib.fakeHash;`, run `nix build`, and replace it with the reported hash. That alternative requires a dependency-fetch step or a prepopulated cache.
- `CGO_ENABLED=0` is for a self-contained pure-Go binary. If a SQLite driver or another dependency needs CGO, enable it and package the Linux runtime dependencies too (for example, deploy the Nix closure rather than copying just the executable). Don't move a dynamically linked Nix binary between VMs and assume its libraries are present.
