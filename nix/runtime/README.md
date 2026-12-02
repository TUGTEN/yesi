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
