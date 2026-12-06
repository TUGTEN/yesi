# yesi

yesi is a single-operator deployment controller for Go apps. The current slice is the Mac dev path: a protected GitHub push queues a build of an explicitly approved synthetic notes fixture, starts it privately, and exposes it after an exact readiness probe. It is not a general-purpose Mac builder or a production deployment.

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
- [Next implementation session](docs/remaining-work.md): completed guest tests, installed Linux service work, and acceptance gates.
- [Staging implementation evidence](docs/staging-evidence.md): gate results and the remaining Linux/KVM blockers.
- [First NixOS deployment test](docs/nixos-deployment-test.md): Linux prerequisites, staging acceptance, and how to update and recover yesi itself.

Linux/KVM isolation, production releases and SQLite clone/restore are separate milestones. Mac fixture artifacts cannot be promoted. Nothing is deployed by running the Go tests.
