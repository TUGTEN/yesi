# Pinned native Linux KVM builder image plus the manifest that pins it.
#
# The result is one immutable store directory holding `manifest.json` and `run`,
# the qemu-vm runner the trusted launcher starts for every build. The launcher
# (internal/guestbuild) owns the manifest schema, the extra QEMU arguments and
# the two guest streams; this file has to agree with that contract, so every
# number below is used both by the VM and by the manifest and is range-checked
# against what the launcher accepts.
{ pkgs, nixpkgs, nixpkgsDarwin }:

let
  lib = pkgs.lib;
  system = pkgs.stdenv.hostPlatform.system;
  console = if system == "aarch64-linux" then "ttyAMA0" else "ttyS0";

  settings = {
    cores = 3;
    memoryMiB = 4096;
    diskMiB = 8192;
    # The host deadline is the authoritative bound; the guest service timeout is
    # longer so the launcher, not the guest, decides when a build is over.
    deadlineSeconds = 1500;
    # Same default source limit the Go adapter applies, and the largest closure
    # `build.LinuxExportLimit` accepts. A larger value is rejected by the
    # launcher, a smaller one would silently fail app builds that do fit.
    maxSourceBytes = 256 * 1024 * 1024;
    maxExportBytes = 128 * 1024 * 1024;
  };

  vm = pkgs.nixos ({ lib, modulesPath, ... }: {
    # The fixture's hot dependencies are pre-realized in the guest store so the
    # guest can evaluate and build a locked app flake without a substitute or a
    # host store. Curated here, never taken from the app's own flake.
    imports = [ "${modulesPath}/virtualisation/qemu-vm.nix" ./profile.nix ];
    system.stateVersion = "26.05";
    networking.hostName = "yesi-builder";
    virtualisation = {
      cores = settings.cores;
      memorySize = settings.memoryMiB;
      diskSize = settings.diskMiB;
      graphics = false;
      useNixStoreImage = true;
      writableStore = true;
      writableStoreUseTmpfs = false;
      sharedDirectories = lib.mkForce { };
      qemu = {
        # KVM only: the runner refuses to start without /dev/kvm, and the
        # launcher never falls back to emulation.
        forceAccel = true;
        guestAgent.enable = false;
        networkingOptions = lib.mkForce [ "-nic none" ];
      };
      additionalPaths = [
        nixpkgs.outPath
        nixpkgsDarwin.outPath
        pkgs.go
        pkgs.stdenv
        pkgs.stdenv.cc
      ];
    };
    boot.kernelModules = [ "9pnet_virtio" "virtio_console" ];
    boot.kernelParams = [ "panic=1" "systemd.getty_auto=no" ];

    # One job per boot. The launcher supplies the read-only source export and
    # both virtio-serial ports; the guest never sees a writable host path.
    systemd.services.yesi-guest-job = {
      wantedBy = [ "multi-user.target" ];
      after = [ "nix-daemon.socket" ];
      path = [ pkgs.coreutils pkgs.util-linux pkgs.systemd ];
      serviceConfig = {
        Type = "oneshot";
        TimeoutStartSec = "${toString (settings.deadlineSeconds + 60)}s";
        StandardOutput = "tty";
        StandardError = "tty";
        TTYPath = "/dev/${console}";
      };
      script = ''
        set -eu
        trap 'systemctl --force --force poweroff || true' EXIT
        mkdir -p /job/source
        mount -t 9p -o trans=virtio,ro,nodev,nosuid yesisource /job/source
        for _ in $(seq 1 600); do
          if [[ -c /dev/virtio-ports/yesi.export && -c /dev/virtio-ports/yesi.meta ]]; then break; fi
          sleep 0.1
        done
        for port in /dev/virtio-ports/yesi.export /dev/virtio-ports/yesi.meta; do
          if [[ ! -c "$port" ]]; then
            echo "yesi-builder: the launcher did not connect $port" >&2
            exit 1
          fi
        done
        # The success status must not exist before the export has finished.
        rm -f /job/meta
        printf 'YESI_BUILDER guest-ready\n'
        # The guest caps its captured closure at the manifest's export bound so
        # the status can report the exact length and digest it will transmit.
        export YESI_MAX_EXPORT_BYTES=${toString settings.maxExportBytes}
        # Standard output is the raw Nix export stream and nothing else.
        # Diagnostics, including the recipe's check-start/check-done markers,
        # stay on this console. The recipe writes the four-line status only
        # after that stream ended and only after every check and build passed.
        /run/current-system/sw/bin/yesi-guest-build /job/source ${system} /job/meta \
          > /dev/virtio-ports/yesi.export
        # A failed build never reaches this line, so status is never sent after
        # a failure. The status crosses its own guest-only port, and the host
        # reads its four complete lines without waiting for another EOF.
        cat /job/meta > /dev/virtio-ports/yesi.meta
        # The host learns the end of the export stream only from the closed
        # chardev, not from a marker. Keep the guest alive for one bounded flush
        # window so QEMU hands both sockets their last bytes before the VM exits.
        sleep 1
        printf 'yesi-builder: export and status sent\n'
      '';
    };
  });

  runner = vm.config.system.build.vm;

  manifest = pkgs.writeText "yesi-builder-manifest.json" (builtins.toJSON {
    version = 1;
    target_system = system;
    runner = "run";
    cores = settings.cores;
    memory_mib = settings.memoryMiB;
    disk_mib = settings.diskMiB;
    deadline_seconds = settings.deadlineSeconds;
    max_source_bytes = settings.maxSourceBytes;
    max_export_bytes = settings.maxExportBytes;
    network = false;
  });
in
assert lib.assertMsg pkgs.stdenv.hostPlatform.isLinux
  "the pinned builder image is native Linux only";
assert lib.assertMsg (settings.cores >= 1 && settings.cores <= 64
  && settings.memoryMiB >= 512 && settings.memoryMiB <= 1048576
  && settings.diskMiB >= 1024 && settings.diskMiB <= 1048576
  && settings.deadlineSeconds >= 1 && settings.deadlineSeconds <= 14400
  && settings.maxSourceBytes >= 1 && settings.maxSourceBytes <= 1073741824
  && settings.maxExportBytes >= 1 && settings.maxExportBytes <= 134217728)
  "the builder manifest must stay inside the ranges internal/guestbuild accepts";
pkgs.runCommand "yesi-builder-image" { } ''
  mkdir -p "$out"
  cp ${manifest} "$out/manifest.json"
  chmod 0444 "$out/manifest.json"
  # The launcher resolves a plain runner name next to the manifest.
  ln -s ${runner}/bin/run-${vm.config.system.name}-vm "$out/run"
  test -x "$out/run"
''
