# Import into a separately pinned, disposable x86_64-linux or aarch64-linux guest image.
{ pkgs, ... }:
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
    substituters = [];
  };
  environment.systemPackages = [ guestBuild ];
}
