# Linux builder launcher contract

Production builds must remain disabled until an operator supplies a separately
reviewed, pinned launcher and guest image implementing this protocol. A
configured absolute executable receives one JSON `GuestJob` on stdin with
`SourceDir`, `ExportPath`, `MaxExportBytes`, and `TargetSystem` fields. It must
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
KVM functionality. The [disposable notes test](../../test/nixos/README.md#disposable-notes-deployment-on-apple-silicon)
uses a test-only typed runner, not this executable protocol.

## Operator package

`package.nix` builds the trusted launcher, the pinned native KVM image, and the
single executable the daemon's `builder_launcher` should name:

```nix
import ./nix/builder/package.nix {
  inherit pkgs nixpkgs;
  nixpkgsDarwin = nixpkgs-darwin-x64;
  src = self.outPath;
}
```

It is Linux only: `pkgs` must be the native Linux package set. `src` must
contain `cmd/yesi-guest-launcher` and `internal/guestbuild`. The package builds
the launcher and runs its own tests in the build sandbox with `coreutils` and a
unix-socket `nc` on its check PATH, bounded by `timeout`; the launcher's
fixture skips its streamed cases when no qualifying client is available. The
result provides `bin/yesi-guest-builder`, a wrapper that

- refuses to run unless `/var/lib/yesi/build` is a provisioned plain
  directory (the module creates it `0700`, `yesi:yesi`, via tmpfiles),
- starts `bin/yesi-guest-launcher` with the pinned image's `manifest.json` and
  that fixed work directory, and
- passes operator arguments (for example `--journal`) through to the launcher.

The fixed work directory makes the launcher's own `flock` on
`<work-dir>/build.lock` a host-wide singleton, so a second build fails closed
instead of running beside the first. It must be private, on a writable
filesystem, with room for the disposable guest disk plus its store image; both
are created under the launcher's temporary workspace and removed after each
build. The wrapper never creates or changes it, so ownership stays with the
module; run the wrapper as the `yesi` service user.

`image.nix` returns one immutable store directory holding `manifest.json` and
`run`, the qemu-vm runner. The manifest is the pinned contract read by
`internal/guestbuild`:

```json
{"version":1,"target_system":"aarch64-linux","runner":"run","cores":3,
 "memory_mib":4096,"disk_mib":8192,"deadline_seconds":1500,
 "max_source_bytes":268435456,"max_export_bytes":134217728,"network":false}
```

Every size is both the VM's real setting and the manifest field, so the
launcher's limits cannot drift from the image it starts. The values stay inside
the ranges `internal/guestbuild` accepts (cores 1..64, memory 512..1048576 MiB,
disk 1024..1048576 MiB, deadline 1..14400 s, source 1..1 GiB, export
1..`build.LinuxExportLimit` = 128 MiB) and `network` is always false. The target
must equal the Go launcher's own architecture.

## Pinned image

`image.nix` imports `profile.nix` and the nixpkgs qemu-vm module. The guest is a
native Linux VM with one writable, disposable store image, three cores, 4 GiB of
memory, an 8 GiB disk, no network interface, no QEMU guest agent, no shared
directory, no SSH, and KVM required with no emulation fallback. The pinned
nixpkgs (`nixpkgs.outPath`), the pinned Darwin nixpkgs source, `go`, and the
default stdenv/cc toolchain are pre-realized in the guest store, mirroring the
hot dependencies of the disposable fixture; they are the only inputs the guest
can evaluate offline. The app's own locked inputs must already be realized in
that store.

Each boot runs one job. The guest mounts the launcher's read-only `yesisource`
share at `/job/source`, waits for both virtio-serial ports, prints
`YESI_BUILDER guest-ready`, runs the recipe with its standard output connected
to `/dev/virtio-ports/yesi.export`, and then copies the success metadata to
`/dev/virtio-ports/yesi.meta`. The export port therefore carries exactly the
`nix-store --export` bytes the host copies and hashes; markers, diagnostics and
status never enter it. The status port is the only source of `Root`,
`Entrypoint`, the export length and the export digest: the console is untrusted
and is only ever parsed for the three fixed timing markers. The script powers
the VM off when it exits, in every outcome, so a successful job ends in a clean
guest poweroff and a failed one still stops the VM. The host deadline is shorter
than the guest service timeout, so the launcher, not the guest, decides when a
build is over.

Ordering across the two virtio-serial ports is explicit: the recipe finishes
writing the export stream, and only then writes its status file, which the image
relays on the status port. A failed check or build never reaches the status
write, so no status is ever sent after a failure. The host reads four complete
status lines and does not wait for another status EOF; it learns the end of the
export stream only when the guest closes that port or the VM exits, after every
byte has been queued. The image keeps the guest alive for one bounded flush
window (one second) after the status write so QEMU hands both sockets their last
bytes before poweroff. Nothing depends on an export EOF arriving while the VM is
still running.

The launcher appends the only QEMU arguments that vary per build: `-no-user-config
-no-reboot -cpu host -display none -monitor none -serial stdio -nic none`,
`-machine gic-version=3,its=off` on arm64, the read-only source virtfs, and the
`yesi.export` and `yesi.meta` chardevs. The image supplies CPU, memory, disk, KVM
and its own `-nic none`, and adds no second accelerator or emulation fallback:
the runner's baked `accel=kvm` stays in force and the launcher's appended
arguments never override it. Beyond the read-only source and the two stream
sockets in its private workspace, the launcher adds no host path. It runs the
guest in its own process group with a death signal, so killing the launcher also
ends the VM.

The guest keeps a bounded console; only three fixed `YESI_BUILDER` markers
(`guest-ready`, `check-start`, `check-done`) feed the sanitized timing record.
Everything else the app prints is ignored for timings.

## Guest recipe (not a launcher)

`profile.nix` is an importable NixOS module for a separately pinned,
**disposable native Linux (x86-64 or ARM64) guest image**. It installs
`yesi-guest-build` and configures Nix for sandboxed, offline builds without
substitutes, without sandbox fallback and without accepting flake configuration.
The image must contain Nix and any already-realized locked inputs/dependencies in
its own private writable store; there is no host store access. The module is not
a complete bootable image, does not configure an agent or mount source, and does
not establish isolation by itself.

Inside that guest, a trusted agent invokes exactly:

```
yesi-guest-build /job/source x86_64-linux /job/result.meta > /job/export.stream
```

The source is an absolute read-only mount containing `flake.lock`. The final
argument is a previously nonexistent, guest-private metadata path. Standard
output is **only** the raw `nix-store --export` stream; diagnostics go to
stderr. `check-start` is printed before `nix flake check` and `check-done` after
it succeeds, and the build follows. The recipe captures the closure into one
guest-private temporary file bounded by `YESI_MAX_EXPORT_BYTES` (the image
passes the manifest's `max_export_bytes`; the default is
`build.LinuxExportLimit`), fails closed if the export is empty or oversized, and
only then transmits those exact bytes on standard output. On success the
metadata file contains exactly four newline-terminated lines: the output store
root, `bin/<name>`, the decimal byte length of the transmitted export, and
`sha256:` followed by its lowercase digest. No metadata is created before
successful export. The agent must return success only if the process and stream
both finish successfully, independently validate these lines, and translate them
to `GuestResult`. It must never interpret source-provided commands as launcher
configuration. The recipe runs `nix flake check` and builds
`packages.<native-linux-system>.default` offline without lock updates, requires
exactly one executable entry in `bin`, and exports its recursive store closure.

The stream is relayed by the host through a bounded copy straight to the private
`ExportPath`; an export that overflows the job or image limit, is empty, or never
closes fails the build and publishes nothing. The host counts and hashes exactly
the bytes it received and requires the status length and digest to match both,
so a truncated, extended or substituted transfer cannot publish. The status
stream is bounded to 1024 bytes and must be exactly the four validated lines. A
store root must match `/nix/store/<32-character nix-base32 digest>-<name>`;
`bin/<name>` must match the launcher's entrypoint pattern; the length must be
canonical decimal; the digest must be 64 lowercase hex characters. A launcher
must not expose that path or any writable host filesystem to the guest, must
share only the adapter's copied `SourceDir` read-only, must supply no host
credentials or app data, and must authenticate/pin the image. Guest Nix settings
and this profile are not a network security boundary; networking stays disabled
at the hypervisor boundary.

## Not yet established

The package and image here have only been evaluated and built on a disposable
Linux host; they have not been booted, and no app has been built through the
Go launcher. Guest isolation, closure completeness, real byte-stream relaying
including the virtio-serial flush ordering above, receiving-guest import, the
x86-64 image, and cancellation of a real QEMU build remain to be exercised on
the intended Linux/KVM host. The Go adapter serializes builds per `Linux`
instance and this package adds one host-wide lock; there is no cross-machine
lock. Production remains disabled until all of that is separately reviewed.
