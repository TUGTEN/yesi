# Pinned, synthetic-only nested builder. The app is not part of this image.
{ pkgs, nixpkgs, nixpkgsDarwin }:
let
  system = pkgs.stdenv.hostPlatform.system;
  console = if system == "aarch64-linux" then "ttyAMA0" else "ttyS0";
  vm = pkgs.nixos ({ lib, modulesPath, ... }: {
    imports = [ "${modulesPath}/virtualisation/qemu-vm.nix" ../../nix/builder/profile.nix ];
    system.stateVersion = "26.05";
    networking.hostName = "yesi-local-builder";
    virtualisation = {
      cores = 3;
      memorySize = 4096;
      diskSize = 8192;
      graphics = false;
      useNixStoreImage = true;
      writableStore = true;
      writableStoreUseTmpfs = false;
      sharedDirectories = lib.mkForce {};
      qemu = {
        forceAccel = true;
        guestAgent.enable = false;
        networkingOptions = lib.mkForce [ "-nic none" ];
      };
      additionalPaths = [ nixpkgs.outPath nixpkgsDarwin.outPath pkgs.go pkgs.stdenv pkgs.stdenv.cc ];
    };
    boot.kernelModules = [ "9pnet_virtio" "virtio_console" ];
    boot.kernelParams = [ "panic=1" "systemd.getty_auto=no" ];
    systemd.services.yesi-fixture-build = {
      wantedBy = [ "multi-user.target" ];
      after = [ "nix-daemon.socket" ];
      path = [ pkgs.coreutils pkgs.gnugrep pkgs.procps pkgs.util-linux ];
      serviceConfig = {
        Type = "oneshot";
        TimeoutStartSec = "26min";
        StandardOutput = "tty";
        StandardError = "tty";
        TTYPath = "/dev/${console}";
      };
      script = ''
        report_pid=
        trap 'if [[ -n "$report_pid" ]]; then kill "$report_pid" || true; fi; systemctl --force --force poweroff' EXIT
        if grep -Fqw yesi.fixture-console /proc/cmdline; then
          (
            while sleep 45; do
              printf '\nYESI_BUILD_PROGRESS\n'
              ps -eo pid,comm,stat,etime,time --sort=-time | head -n 8 || true
            done
          ) >&2 &
          report_pid=$!
        fi
        mkdir -p /job/source
        mount -t 9p -o trans=virtio,ro,nodev,nosuid yesisource /job/source
        for i in $(seq 1 100); do
          if [[ -c /dev/virtio-ports/yesi.export ]]; then break; fi
          sleep .1
        done
        /run/current-system/sw/bin/yesi-guest-build /job/source ${system} /job/meta > /dev/virtio-ports/yesi.export
        mapfile -t meta < /job/meta
        printf '\nYESI_BUILD_COMPLETE %s %s\n' "''${meta[0]}" "''${meta[1]}"
      '';
    };
  });
in vm.config.system.build.vm
