# The disposable notes runtime for the local integration test. Nothing in this
# image is built from notes source. QEMU has no network interface.
{ pkgs }:
let
  ctl = pkgs.writeShellApplication {
    name = "yesi-local-runtime";
    runtimeInputs = with pkgs; [ coreutils curl gnugrep jq nix sqlite systemd util-linux ];
    text = builtins.readFile ./local-runtime.sh;
  };
  vm = pkgs.nixos ({ lib, modulesPath, ... }: {
    imports = [ "${modulesPath}/virtualisation/qemu-vm.nix" ];
    system.stateVersion = "26.05";
    networking = { hostName = "yesi-local-runtime"; useDHCP = false; };
    virtualisation = {
      cores = 2;
      memorySize = 2048;
      diskSize = 4096;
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
    };
    boot.kernelModules = [ "9pnet_virtio" "virtio_console" ];
    boot.kernelParams = [ "panic=1" ];
    services.openssh.enable = false;
    nix.settings.substituters = [];
    environment.systemPackages = [ ctl ];
    users.groups.notes = {};
    users.users.notes = { isSystemUser = true; group = "notes"; };
    systemd.services.fixture-qga = {
      wantedBy = [ "multi-user.target" ];
      startLimitIntervalSec = 0;
      serviceConfig.Restart = "on-failure";
      serviceConfig.RestartSec = "200ms";
      serviceConfig.ExecStart = "${pkgs.qemu_kvm}/bin/qemu-ga --path=/dev/virtio-ports/org.qemu.guest_agent.0 --allow-rpcs=guest-sync-delimited,guest-ping,guest-exec,guest-exec-status";
    };
    systemd.services.fixture-notes = {
      serviceConfig = {
        User = "notes";
        Group = "notes";
        EnvironmentFile = "/run/yesi-notes.env";
        ExecStart = "${pkgs.bash}/bin/bash -c 'exec \"$NOTES_ENTRY\"'";
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ReadWritePaths = [ "/var/lib/yesi-notes/data" ];
      };
    };
  });
in vm.config.system.build.vm
