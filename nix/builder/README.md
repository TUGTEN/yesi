# Linux builder launcher contract

Production builds must remain disabled until an operator supplies a separately
reviewed, pinned launcher and guest image implementing this protocol. The
[disposable notes test](../../test/nixos/README.md#disposable-notes-deployment-on-apple-silicon)
uses a test-only typed runner, not the configured executable protocol. The Go adapter does not isolate a
launcher, enforce its disk quota, verify a Nix export's semantics, or prove that
checks ran. Do not use an untrusted executable or a host Nix build as a launcher.

The configured absolute executable receives one JSON `GuestJob` on stdin with
`SourceDir`, `ExportPath`, `TargetSystem`, and `MaxExportBytes` fields. It must
return a JSON `GuestResult` on stdout with `Root` and `Entrypoint`, and exit zero
only after a locked flake build and all app checks succeed. No environment is
inherited. The launcher must use a disposable isolated guest, enforce resource
limits including source/workspace/export disk usage, keep credentials and host
store inaccessible, export the complete recursive closure including dynamic
libraries, and clean up the guest before returning on success, failure, or
cancellation. A killed launcher must not leave a running guest. The export is
written at `ExportPath`; the adapter validates its size and hashes its bytes.
The guest must not have write access to the artifact directory itself.

The adapter publishes a read-only content-addressed export and a separate
`<export>.root` file containing its absolute store root and a newline. A private
manifest record binds the exact manifest and root; consumers must independently
verify the export, root and entrypoint in the receiving guest before execution.
The adapter's fake-runner tests do not prove isolation, closure completeness, or
KVM functionality.

## Guest recipe (not a launcher)

`profile.nix` is an importable NixOS module for a separately pinned,
**disposable native Linux (x86-64 or ARM64) guest image**. It installs `yesi-guest-build` and
configures Nix for sandboxed, offline builds without substitutes. The image
must contain Nix and any already-realized locked inputs/dependencies in its
own private writable store; there is no host store access. Import the module
in the image's pinned NixOS configuration, for example
`imports = [ /path/to/yesi/nix/builder/profile.nix ];`. The module is not a
complete bootable image, does not configure an agent or mount source, and does
not establish isolation by itself.

Inside that guest, a future trusted agent invokes exactly:

```
yesi-guest-build /job/source x86_64-linux /job/result.meta > /job/export.stream
```

The source is an absolute read-only mount containing `flake.lock`. The final
argument is a previously nonexistent, guest-private metadata path. Standard
output is **only** the raw `nix-store --export` stream; diagnostics go to
stderr. On success the metadata file contains exactly two newline-terminated
lines: the output store root and `bin/<name>`. No metadata is created before
successful export. The agent must return success only if the process and stream
both finish successfully, independently validate these lines, and translate
them to `GuestResult`. It must never interpret source-provided commands as
launcher configuration. The recipe runs `nix flake check` and builds
`packages.<native-linux-system>.default` offline without lock updates, requires exactly
one executable entry in `bin`, and exports its recursive store closure.

This example uses a guest-local file to illustrate the byte stream, not a host
mount. A launcher must instead relay stdout through a host-enforced bounded
stream directly to the private `ExportPath`, fail on overflow, and never expose
that path or any writable host filesystem to the guest. It must share only the
adapter's copied `SourceDir` read-only, supply no host credentials or app data,
and use KVM without TCG fallback. It must disable guest networking at the
hypervisor boundary until an explicit host policy exists; guest Nix settings and
this profile are not a network security boundary. Enforce CPU, memory, disk,
source and export limits, one-build serialization, cancellation and VM cleanup,
and authenticate/pin the image. The fixture is not a production image or
launcher. Production remains disabled until those pieces and this recipe have
been separately reviewed and exercised on the intended Linux/KVM host.

The Go adapter serializes builds per `Linux` instance, including source copy and
publication; cancellation while waiting releases the caller. This is not a
cross-process or cross-instance lock: the deployment/launcher must enforce a
single build across all instances using the guest resources.
