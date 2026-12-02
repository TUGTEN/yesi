# First Linux staging milestone — evidence and blockers

**The read-only CLI milestone passed offline. The staging deployment and controller recovery milestone is not complete.** Do not enable a real staging route with the current guest adapters. No host, DNS, tunnel, credentials, or published release was used or changed.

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
