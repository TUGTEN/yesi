# Private Linux runtime supervisor and guest agent

`yesi-guest-runtime serve` is a long-lived host supervisor; `yesi-guest-runtime
agent` runs only inside the pinned guest image. The supervisor is the sole owner
of QEMU and the operator-authorized app disk. It exposes a typed JSON protocol on
a private unix socket; the yesid adapter posts those RPCs directly. There is no
command/path/URL proxy, no app-supplied environment, and no test/debug mutation
endpoint. Every refusal is fail-closed and must become HTTP 503 at the host.

ARM64 package and image realization and the image contract check have run on the disposable NixOS controller. These are not guest boot or deployment tests. See the [staging evidence](../../docs/staging-evidence.md#installed-service-implementation-session--2026-12-03-utc) for tested pins and acceptance results.

## Files and flake outputs

| Path | Purpose |
|---|---|
| `package.nix` | Builds `cmd/yesi-guest-runtime` (host supervisor + guest agent). |
| `guest.nix` | Guest profile: restricted qemu-ga, single `yesi-app.service`, no NIC/SSH/substitutes. |
| `image.nix` | Pinned 6.18 NixOS QEMU runner wrapper plus `image.json`. |
| `image-check.nix` | Build-time image contract check (no KVM boot). |

`packages.<native-linux-system>.installed-runtime` supplies the supervisor and the pinned `.image` derivation to the [module](../module.nix). `checks.<native-linux-system>.installed-runtime-image` verifies the image metadata without booting a guest.

The image contains a plain `bin/run-yesi-runtime-vm` exec wrapper (no symlink)
around the runner, and:

```json
{"version":1,"system":"aarch64-linux","cores":2,"memory_mib":2048,
 "system_disk_mib":4096,"volume_mount":"/var/lib/yesi-app",
 "agent":"/run/current-system/sw/bin/yesi-guest-runtime","agent_version":1}
```

The supervisor requires `limits.cores`/`limits.memory_mib` to **equal** the image
values and `target_system` to equal the image system. The image keeps
`networkingOptions = mkForce [ "-nic none" ]`, KVM required, no TCG; the
supervisor never adds a NIC.

## Supervisor policy file

The packaged unit reads `LoadCredential=runtime.json:<source>` and installs a `0400` copy as the service user under `/run/yesi-runtime`. It passes that copy to `serve --config`; the supervisor does not relax its file-mode checks for systemd's ACL-readable credential.
Unknown fields are rejected.

```json
{
  "version": 1,
  "state_dir": "/var/lib/yesi-runtime",
  "socket": "/run/yesi-runtime/control.sock",
  "image": "/nix/store/...-yesi-runtime-image",
  "disk": "/var/lib/yesi-runtime/volume/notes.ext4",
  "volume_id": "db78badf-7fe7-402b-8cb0-48ccdb29db3e",
  "artifact_dir": "/var/lib/yesi/artifacts",
  "app": "notes", "env": "staging", "repository_id": 123,
  "target_system": "aarch64-linux",
  "app_environment_file": "/run/credentials/yesi-runtime.service/app.env",
  "limits": {
    "cores": 2, "memory_mib": 2048, "max_disk_bytes": 8589934592,
    "max_export_bytes": 134217728, "max_forward_response_bytes": 262144,
    "boot_timeout_seconds": 180, "operation_timeout_seconds": 360,
    "forward_timeout_seconds": 15
  }
}
```

- `app_environment_file` is optional and accepts only
  `YESI_FIXTURE_WRITE=0|1` and `YESI_FIXTURE_PASSWORD=<8..128 chars from
  A-Za-z0-9._+->`. The guest always supplies `LISTEN_ADDR=127.0.0.1:18080`,
  `DATA_DIR=/var/lib/yesi-app/data`, `YESI_COMMIT`, `YESI_APP_ENTRY`. No RPC
  accepts an environment. If no password is provisioned, the guest generates an
  unguessable per-boot password in `/run` tmpfs, so notes starts but `/notes`
  stays closed.
- `disk` is operator-provisioned, never created/formatted by the supervisor. The
  path may not contain symlinks; it is opened `O_NOFOLLOW`, `flock`ed
  exclusively (works across supervisors with different state dirs), and passed
  to QEMU as an inherited fdset (`-add-fd fd=3`, `file=/dev/fdset/1`). The
  supervisor persists `dev`/`inode`/size from the first verified boot and
  re-checks them on every `Boot` and `Inspect`; a replaced file (even with a
  cloned UUID/receipt), a size change, or an unlinked active disk blocks.
- `volume_id` is mounted by UUID in the guest and verified with `findmnt`.
  There is no `mkfs`, empty-volume init or data restore.
- `state_dir` holds the exclusive supervisor lock, `state.json` and the private
  handoff. An unclean recorded stop (`Clean=false` after a crash, timeout or
  failed stop) refuses the next `Boot`.
- Systemd requirements (parent-owned `module.nix`): separate
  `yesi-runtime.service` as user `yesi`, `RuntimeDirectory=yesi-runtime`
  (socket), `StateDirectory=yesi-runtime`, `UMask=0077`, `NoNewPrivileges`,
  `PrivateTmp`, `ProtectSystem=strict`, `ProtectHome`,
  `DevicePolicy=closed`, `DeviceAllow=/dev/kvm rw`, and
  `KillMode=mixed` + `TimeoutStopSec=90` so SIGTERM runs the clean guest stop
  before the cgroup is killed. The controller (`yesid`) restart does not stop
  this unit or the writer; a supervisor restart is an unplanned stop.

## RPC contract

HTTP/1.1 over `AF_UNIX`, JSON bodies, all lifecycle calls `POST`. Success is
`204` (or `200` JSON for inspect/health/forward); refusal is `409
{"error":"..."}`, malformed `400`, shutting down `503`. Shared types:
`internal/guestruntime/protocol.go`. `GET /v1/health` is read-only.

| Route | Body | Success condition |
|---|---|---|
| `/v1/inspect` | — | fresh guest boot id, volume UUID, receipt, readiness, MainPID; also re-checks bound disk identity |
| `/v1/boot` | — | new boot id, configured volume, exact persisted receipt, no writer; refuses unclean stop or replaced disk |
| `/v1/prepare` | `{previous, receipt, artifact:{manifest,location,root}}` | guest imports/verifies export, records candidate, starts writer; fresh probe returns the exact candidate, ready, pid>0 |
| `/v1/confirm` | `{receipt}` | exact observed ready candidate becomes active |
| `/v1/abort` | `{receipt}` | exact observed candidate is stopped and recorded aborted; no restore/replay |
| `/v1/stop` | `{receipt}` | exact active ready receipt: guest stops writer, syncs, unmounts; QEMU reaped; clean stopped state |
| `/v1/resume` | `{receipt, artifact}` | exact stopped receipt on a new boot, export re-verified/imported, writer ready; no new receipt/generation |
| `/v1/forward` | `{boot_id, volume_id, receipt, method, path, headers}` | fresh probe matches boot/volume/exact active ready receipt; only `GET /version` and authenticated `GET`/`POST /notes` |

`artifact.location` is the published export inside `artifact_dir`; the supervisor
re-runs `build.VerifyLinuxArtifact`, enforces `max_export_bytes`, hard-links (or
bounded-copies across filesystems) into its private read-only handoff and removes
staged files after the operation. Forwarding has no body/query/redirect/arbitrary
URL; one `Authorization` value is accepted only for `/notes`; response bodies are
bounded and only `Content-Type`, `Cache-Control`, `WWW-Authenticate` cross back.

## Guest behavior

QEMU is launched with a read-only 9p handoff (tag `yesiruntime`) and a
virtio-serial socket in the private state dir; the image allows qemu-ga only
`guest-sync-delimited,guest-ping,guest-exec,guest-exec-status`. The guest agent:

- mounts the existing filesystem by UUID, no mkfs/init;
- copies the handed-off export once into a root-only file under `/run` while it
  hashes those bytes, imports exactly that bounded copy, then checks root
  membership, bounded `--query --requisites`, `--verify-path` for every path,
  and a regular executable entrypoint reached from the root without any symlink
  component;
- reads a recorded receipt only with `O_NOFOLLOW`, as a bounded regular file; a
  symlinked, special or oversized receipt blocks;
- generation 1 needs no receipt/candidate/writer/app data; later generations
  need the exact active previous receipt, a ready writer and the retained
  `data/notes.db`;
- writes receipts atomically (`0600`) and binds the running writer to
  `/run/yesi-app.binding` (receipt without phase);
- readiness requires unit active, MainPID > 0, `/proc/<pid>/exe` equal to
  `YESI_APP_ENTRY`, and `/readyz` returning `X-Yesi-Commit: <commit>`; a failed
  MainPID lookup is an error, never "no writer";
- `resume` requires a stopped writer, the exact receipt and a non-empty regular
  `data/notes.db` reached without any symlink component, then re-verifies the
  export before starting the writer.

`yesi-app.service` is a singleton and runs with a private `/dev`, no access to
`/run/yesi-handoff`, and no access to the qemu-ga virtio-serial control channel;
the state lock and disk `flock` add two more one-writer guards. Across a yesid
restart the guest/writer keep running.

## Limitations

- An ARM64 image realization is not proof of the QEMU launch contract. The fake-guest tests cover orchestration, locks, protocol bounds and fail-closed checks only. See [installed evidence](../../docs/staging-evidence.md#installed-service-implementation-session--2026-12-03-utc) for the actual service boundary reached.
- The image assumes the NixOS `qemu-vm` runner appends extra args and QEMU
  supports `-add-fd`/`/dev/fdset` and 9p `virtio` (same mechanisms as the
  fixture), but the packaged image still needs a KVM run.
- Forwarding is limited to the reviewed notes routes; other apps need a reviewed
  protocol addition, not a generic proxy.
- Volume provisioning, controller upgrade/recovery and reattach authorization
  stay with the operator and yesid's typed driver/intent store. x86-64, host
  reboot and installed-service parity are separate gates.
