# yesi

yesi is a single-operator deployment controller for Go apps. We test yesi by deploying its own [synthetic Notes app](examples/notes). The deployment must serve the expected commit and preserve data across upgrades and failed builds.

## Notes deployment tests

On a Mac, run the offline deployment test from the repository root:

```sh
YESI_TEST_OFFLINE_MAC=1 go test -mod=vendor -count=1 -timeout=9m -v ./cmd/yesid -run '^TestOfflineMacProtectedPush$'
```

The Mac test simulates GitHub, sends signed pushes directly to the webhook handler and builds the trusted Notes fixture natively. It checks the served revisions for A and B, one source download per commit despite duplicate deliveries, anonymous access denial and migrated data after B. When C fails to build, B must still serve its revision.

On Apple Silicon with nested KVM support and Lima, run the [installed NixOS test](test/nixos/lima-installed-README.md) from a clean, reviewed commit:

```sh
bash test/nixos/run-installed-local.sh --full
```

This runs the packaged service, disposable builder and runtime guests, and a simulated GitHub source. It also checks controller restart and retained data after runtime replacement. [Real GitHub delivery](docs/nixos-deployment-test.md) is a separate operator-run check. A webhook acknowledgement alone does not prove that the new version is serving.

## Local checks

Run `bash scripts/check-fast.sh` before pushing. It checks the release lookup against a loopback fixture, the controller's schema guard, and the Notes forward migration. GitHub Actions runs the same fast checks on pushes and pull requests. These checks do not install Yesi or exercise the NixOS/KVM release gates.

For the full Go suites:
```sh
go test -mod=vendor ./...
(cd examples/notes && go test -mod=vendor ./...)
```

- [Mac dev walkthrough](test/live/README.md): configure a separate GitHub App and Cloudflare Tunnel, replay the offline flow, and verify a real push at `https://yesi-dev-notes.0kv.in/`.
- [Private dashboard](docs/dashboard.md): run `go run -mod=vendor ./cmd/yesi dashboard --demo` to see the all-app overview without a daemon. Configure local observer sockets to view your own apps. See the [offline browser proof](docs/review/index.html).
- [Check for a CLI update](docs/cli-update.md): `yesi update` is read-only; it never replaces the CLI or controller.
- [Contracts](docs/contracts-v1.md) and [v1 implementation plan](docs/implementation-plan.md).
- [Installed Linux guest path](docs/installed-guests.md): opt-in volume policy, packaged launchers, and disposable acceptance commands.
- [Notes deployment evidence](docs/staging-evidence.md): which checks ran, what they proved and what remains unverified.
- [First NixOS deployment test](docs/nixos-deployment-test.md): Linux prerequisites, staging acceptance, and how to update and recover yesi itself.

The Mac fixture is not a sandbox. Its artifacts cannot be promoted. These Go tests do not deploy to a live host.
