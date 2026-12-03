# Pinned disposable native Linux guest image for one yesi runtime supervisor.
# The image has no NIC, no SSH, no substitutes and no host mounts beyond the
# supervisor's read-only job directory. Cores and memory are baked in and must
# equal the operator limits the supervisor validates against image.json.
{ pkgs
, yesiGuestRuntime
, cores ? 2
, memoryMiB ? 2048
, systemDiskMiB ? 8192
}:
let
  system = pkgs.stdenv.hostPlatform.system;
  vm = pkgs.nixos ({ lib, modulesPath, ... }: {
    imports = [
      "${modulesPath}/virtualisation/qemu-vm.nix"
      ./guest.nix
    ];
    system.stateVersion = "26.05";
    boot.kernelPackages = pkgs.linuxPackages_6_18;
    networking.hostName = "yesi-runtime";
    virtualisation = {
      cores = cores;
      memorySize = memoryMiB;
      diskSize = systemDiskMiB;
      graphics = false;
      useNixStoreImage = true;
      writableStore = true;
      writableStoreUseTmpfs = false;
      sharedDirectories = lib.mkForce { };
      qemu = {
        forceAccel = true;
        guestAgent.enable = false;
        networkingOptions = lib.mkForce [ "-nic none" ];
      };
    };
    environment.systemPackages = [ yesiGuestRuntime ];
  });
  meta = pkgs.writeText "yesi-runtime-image.json" (builtins.toJSON {
    version = 1;
    inherit system cores;
    system_disk_mib = systemDiskMiB;
    memory_mib = memoryMiB;
    volume_mount = "/var/lib/yesi-app";
    agent = "/run/current-system/sw/bin/yesi-guest-runtime";
    agent_version = 1;
  });
in
pkgs.runCommand "yesi-runtime-image" { } ''
  mkdir -p $out/bin
  # A plain exec wrapper keeps the image directory free of symlinks while the
  # pinned NixOS runner keeps its own absolute store paths.
  printf '%s\n' '#!/bin/sh' 'exec ${vm.config.system.build.vm}/bin/run-yesi-runtime-vm "$@"' > $out/bin/run-yesi-runtime-vm
  chmod 0555 $out/bin/run-yesi-runtime-vm
  cp ${meta} $out/image.json
''
