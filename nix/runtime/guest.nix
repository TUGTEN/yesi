# Guest profile for the pinned yesi runtime image. It is not a complete image:
# import it from a separately pinned NixOS configuration that also installs the
# packaged yesi-guest-runtime and supplies the QEMU runner. No NIC, no SSH, no
# substitutes, and no host mounts are configured here.
{ lib, pkgs, ... }:
{
  networking.networkmanager.enable = false;
  networking.useDHCP = false;
  networking.firewall.enable = true;
  services.openssh.enable = false;

  boot.kernelModules = [ "9pnet_virtio" "virtio_console" ];
  boot.kernelParams = [ "panic=1" ];

  nix.settings = {
    experimental-features = [ "nix-command" "flakes" ];
    sandbox = true;
    substituters = lib.mkForce [ ];
  };
  environment.systemPackages = [ pkgs.nix ];

  users.groups.yesi-app = { };
  users.users.yesi-app = {
    isSystemUser = true;
    group = "yesi-app";
  };

  # The only guest control channel. The supervisor's private state directory is
  # the sole holder of this virtio-serial socket.
  systemd.services.qemu-guest-agent = {
    wantedBy = [ "multi-user.target" ];
    startLimitIntervalSec = 0;
    serviceConfig = {
      Restart = "on-failure";
      RestartSec = "200ms";
      ExecStart = "${pkgs.qemu_kvm}/bin/qemu-ga --path=/dev/virtio-ports/org.qemu.guest_agent.0 --allow-rpcs=guest-sync-delimited,guest-ping,guest-exec,guest-exec-status";
    };
  };

  # Started only by the guest agent for an exact verified receipt. systemd
  # keeps at most one writer for this unit.
  systemd.services.yesi-app = {
    description = "yesi staged application";
    serviceConfig = {
      User = "yesi-app";
      Group = "yesi-app";
      EnvironmentFile = "/run/yesi-app.env";
      ExecStart = "${pkgs.bash}/bin/bash -c 'exec \"$YESI_APP_ENTRY\"'";
      NoNewPrivileges = true;
      ProtectSystem = "strict";
      ProtectHome = true;
      PrivateTmp = true;
      # The writer gets a private /dev, so it cannot open the qemu-ga
      # virtio-serial control channel or any other guest device, and it cannot
      # read the supervisor handoff that carries the verified export and job.
      PrivateDevices = true;
      InaccessiblePaths = [ "-/dev/virtio-ports" "/run/yesi-handoff" ];
      ReadWritePaths = [ "/var/lib/yesi-app/data" ];
      Restart = "no";
    };
  };

  systemd.tmpfiles.rules = [
    "d /var/lib/yesi-app 0755 root root -"
    "d /run/yesi-handoff 0700 root root -"
  ];
}
