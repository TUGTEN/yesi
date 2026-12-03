# Linux runtime guest

The production `serve-linux` path has no executable guest-driver protocol.
`linuxhost.Open` accepts a pinned launcher path but does not execute it; without
an explicitly injected driver, lifecycle methods fail closed and HTTP returns
503. Do not configure this as a live runtime.

The [disposable notes test](../../test/nixos/README.md#disposable-notes-deployment-on-apple-silicon)
injects a fixture-only driver. It boots a separate NixOS runtime, mounts a
preprovisioned volume, verifies and imports the exact export inside that guest,
and starts notes there as an unprivileged process. The host records intents
before prepare, confirm, and abort and accepts only a fresh inspection of the
expected boot, volume, and receipt. A mismatch or pending intent blocks routing.

The `--upgrade-recovery` mode switches writers only after stopping the old
process. It retains the previous confirmed receipt separately from the candidate
and never restarts the old writer after an ambiguous switch. The test owns QEMU;
closing and reopening the controller releases and reacquires the writer lease
without stopping the serving guest. Planned reattach requires a durable stop
record and a reaped VM, then the exact prior receipt on the authorized disk.
Successful reattach changes only the recorded boot identity, not the activation
or generation. There is no automatic retry, disk initialization, or data restore.

The routes remain loopback-only; the note write is enabled only for the recovery
fixture. A production launcher and production routing remain separate work.
