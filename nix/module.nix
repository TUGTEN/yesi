{ config, lib, pkgs, ... }:
let
  cfg = config.services.yesi;
  bridge = role: "${cfg.package}/bin/yesid control --socket /var/lib/yesi/${role}.sock";
  roleKeys = role: keys: map (key: ''restrict,command="${bridge role}" ${key}'') keys;
in {
  options.services.yesi = {
    enable = lib.mkEnableOption "the yesi Linux staging controller";
    package = lib.mkOption { type = lib.types.package; description = "Pinned yesi package."; };
    configFile = lib.mkOption { type = lib.types.str; description = "Absolute path to a private runtime JSON configuration outside the Nix store."; };
    adminKeys = lib.mkOption { type = lib.types.listOf lib.types.str; default = []; description = "Public keys restricted to the admin control bridge."; };
    observerKeys = lib.mkOption { type = lib.types.listOf lib.types.str; default = []; description = "Public keys restricted to the observer control bridge."; };
  };
  config = lib.mkIf cfg.enable {
    assertions = [
      { assertion = lib.hasPrefix "/" cfg.configFile && !(lib.hasPrefix "/nix/store/" cfg.configFile); message = "yesi config must be an absolute runtime path outside the Nix store"; }
      { assertion = lib.all (key: !(lib.hasInfix "\n" key || lib.hasInfix "\r" key) && (lib.hasPrefix "ssh-ed25519 " key || lib.hasPrefix "ssh-rsa " key)) (cfg.adminKeys ++ cfg.observerKeys); message = "yesi SSH keys must be plain single-line public keys"; }
    ];
    users.groups.yesi = {};
    users.users.yesi = {
      isSystemUser = true;
      group = "yesi";
      shell = pkgs.bashInteractive;
      home = "/var/lib/yesi";
      openssh.authorizedKeys.keys = roleKeys "admin" cfg.adminKeys ++ roleKeys "observer" cfg.observerKeys;
    };
    environment.systemPackages = [ cfg.package ];
    systemd.services.yesi = {
      description = "yesi staging controller";
      wantedBy = [ "multi-user.target" ];
      after = [ "network.target" ];
      serviceConfig = {
        User = "yesi";
        Group = "yesi";
        StateDirectory = "yesi";
        StateDirectoryMode = "0700";
        UMask = "0077";
        ExecStart = "${cfg.package}/bin/yesid serve-linux --config ${lib.escapeShellArg cfg.configFile}";
        Restart = "on-failure";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = true;
      };
    };
  };
}
