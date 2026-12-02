# Linux runtime guest (not implemented)

There is currently no pinned launcher, guest controller, or runnable NixOS guest
profile in this lane. `linuxhost.Open` accepts an absolute operator-provided
launcher path but never executes it. All lifecycle methods fail closed and the
HTTP handler returns 503. Do not configure this as a functioning runtime.

A future implementation must independently observe a per-boot guest identity
and exact operation receipt, import and verify the digest-bound closure in the
guest (never the host store), mount only a previously provisioned retained
volume, persist intents before effects, and re-observe before routing after
restart. It must not implicitly initialize, restore, or replay an ambiguous
operation. Host-side artifact validation is not guest-side verification or a
substitute for isolation.

The host package also contains a private, currently unconnected durable state
store for an exact receipt, guest identity (app, staging, volume ID and boot
ID), and an optional in-flight intent. Its reconciliation helper rejects any
pending intent or mismatch with a separately supplied inspection, including a
changed boot ID. It does not perform inspection, transition a boot identity,
execute a driver, or enable routing. Its caller must hold the host writer lease
and mutex and durably record an intent before taking an action. This seam alone
is not a lifecycle controller or a recovery policy.

No executable guest-driver protocol exists yet, so there are no command examples
that could actually be run. A pinned driver, independently observed guest state,
volume provisioning/verification, fresh probes, safe boot-change recovery,
operation transition enforcement, and private endpoint routing remain necessary
before this runtime can be enabled. No application code is executed here.
