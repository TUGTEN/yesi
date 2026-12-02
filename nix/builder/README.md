# Linux builder launcher contract

No concrete guest image or KVM launcher is provided here. Production builds must
remain disabled until an operator supplies a separately reviewed, pinned launcher
and guest image implementing this protocol. The Go adapter does not isolate a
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
