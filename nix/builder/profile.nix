# Import into a separately pinned, disposable x86_64-linux or aarch64-linux guest image.
{ pkgs, lib, ... }:
let
  guestBuild = pkgs.writeShellApplication {
    name = "yesi-guest-build";
    runtimeInputs = [ pkgs.nix pkgs.coreutils pkgs.findutils ];
    text = builtins.readFile ./guest-build.sh;
  };
in {
  networking.networkmanager.enable = false;
  networking.useDHCP = false;
  networking.firewall.enable = true;
  services.openssh.enable = false;
  nix.settings = {
    experimental-features = [ "nix-command" "flakes" ];
    sandbox = true;
    # Never build without the sandbox and never let the app's flake configure
    # evaluation; the image has no substitutes and no host store.
    sandbox-fallback = false;
    accept-flake-config = false;
    # NixOS appends the public cache to this setting; the image must have none.
    substituters = lib.mkForce [ ];
  };
  environment.systemPackages = [ guestBuild ];
}
