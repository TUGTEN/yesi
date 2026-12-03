# Reusable NixOS base for the disposable Lima controller used by
# test/nixos/run-installed-local.sh (pinned nixos-lima v0.2.2 aarch64 image).
#
# It reproduces the guest's own admin path - key-only SSH as the Lima user,
# passwordless wheel sudo, dhcpcd networking and the root/boot filesystems - so
# the installed node can be activated with the built system's own
# switch-to-configuration and `limactl shell` keeps working afterwards. The
# system itself is evaluated from the checkout's locked flake nixpkgs input.
# Fixture setup (fixtures, yesid configuration, builder/runtime guests) belongs
# to test/nixos/installed-node.nix; it is not duplicated here.
{ config, lib, pkgs, ... }:
{
  # Matches the pinned nixos-lima image release; a disposable guest only.
  system.stateVersion = "26.05";

  networking.useDHCP = true;
  networking.firewall.enable = true;

  services.openssh = {
    enable = true;
    # Same paths the image already uses, so activation keeps the host keys that
    # the host's Lima ssh.config pins.
    hostKeys = [
      { path = "/etc/ssh/ssh_host_ed25519_key"; type = "ed25519"; }
      { path = "/etc/ssh/ssh_host_rsa_key"; type = "rsa"; bits = 4096; }
    ];
  };

  security.sudo.wheelNeedsPassword = false;
  users.mutableUsers = true;

  nix.settings.experimental-features = [ "nix-command" "flakes" ];
  documentation.enable = false;
  documentation.nixos.enable = false;

  # Same layout as the pinned image. The controller never reboots, so these
  # entries only keep activation from declaring a different root filesystem.
  fileSystems."/" = {
    device = "/dev/disk/by-label/nixos";
    fsType = "ext4";
    options = [ "noatime" "nodiratime" "discard" ];
  };
  fileSystems."/boot" = {
    device = "/dev/vda1";
    fsType = "vfat";
    options = [ "defaults" ];
  };
  # The pinned image mounts the Lima cloud-init ISO here. Declaring it keeps
  # switch-to-configuration from trying to stop an unrelated mount.
  fileSystems."/mnt/lima-cidata" = {
    device = "/dev/disk/by-label/cidata";
    fsType = "auto";
    options = [ "ro" "mode=0700" "dmode=0700" "overriderockperm" "exec" "uid=0" ];
    noCheck = true;
  };
  swapDevices = [ ];
  boot.loader.systemd-boot.enable = false;
  boot.loader.grub.enable = false;

  # The nixos-lima image has no python3; installed-acceptance.py runs on it.
  environment.systemPackages = [ pkgs.python3 ];

  # The pinned nixos-lima image ships /etc/ssh/authorized_keys.d as 0700, while
  # a fresh NixOS creates it 0755 and sshd reads AuthorizedKeysFile as the
  # target user. Restore the fresh-system mode on this disposable controller so
  # the installed service's role keys are readable after the switch.
  system.activationScripts.yesiLimaAuthorizedKeysDir = {
    deps = [ "etc" ];
    text = ''
      dir=/etc/ssh/authorized_keys.d
      if [ ! -d "$dir" ] || [ -L "$dir" ] || [ "$(stat -c %u:%g "$dir")" != 0:0 ]; then
        echo 'unexpected owner or type for the disposable SSH public-key directory' >&2
        exit 1
      fi
      chmod 0755 "$dir"
    '';
  };

  assertions = [
    {
      assertion = config.services.openssh.enable;
      message = "the installed controller must keep Lima admin SSH enabled";
    }
  ];
}
