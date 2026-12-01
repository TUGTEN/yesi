# yesi

yesi is a single-operator deployment controller for Go apps. The current slice is the Mac dev path: a protected GitHub push queues a build of an explicitly approved synthetic notes fixture, starts it privately, and exposes it after an exact readiness probe. It is not a general-purpose Mac builder or a production deployment.

```sh
go test -mod=vendor ./...
(cd examples/notes && go test -mod=vendor ./...)
```

- [Mac dev walkthrough](test/live/README.md): configure a separate GitHub App and Cloudflare Tunnel, replay the offline flow, and verify a real push at `https://yesi-dev-notes.0kv.in/`.
- [Contracts](docs/contracts-v1.md) and [v1 implementation plan](docs/implementation-plan.md).

Linux/KVM isolation, production releases and SQLite clone/restore are separate milestones. Mac fixture artifacts cannot be promoted. Nothing is deployed by running the Go tests.
