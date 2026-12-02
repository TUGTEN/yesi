{ config, lib, pkgs, ... }:
let
  cfg = config.services.yesi;
  bridge = role: "${cfg.package}/bin/yesid control --socket /var/lib/yesi/${role}.sock";
  roleKeys = role: keys: map (key: ''restrict,command="${bridge role}" ${key}'') keys;
  keyParts = key: builtins.match "(ssh-ed25519|ssh-rsa) ([A-Za-z0-9+/]+=*)([ \t].*)?" key;
  keys = cfg.adminKeys ++ cfg.observerKeys;
  validKey = key: !(lib.hasInfix "\n" key || lib.hasInfix "\r" key) && keyParts key != null;
  keyIDs = map (key: builtins.elemAt (keyParts key) 1) keys;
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
      { assertion = builtins.match "/[A-Za-z0-9_./-]+" cfg.configFile != null && !(lib.hasPrefix "/nix/store/" cfg.configFile); message = "yesi config must be an absolute runtime path outside the Nix store"; }
      { assertion = lib.all validKey keys; message = "yesi SSH keys must be plain single-line public keys"; }
      { assertion = lib.all validKey keys && lib.length (lib.unique keyIDs) == lib.length keys; message = "use a distinct SSH key for each yesi grant"; }
      { assertion = keys == [] || config.services.openssh.enable; message = "configure OpenSSH explicitly before granting yesi SSH roles"; }
    ];
    users.groups.yesi = {};
    users.groups.kvm = {};
    users.users.yesi = {
      isSystemUser = true;
      group = "yesi";
      extraGroups = [ "kvm" ];
      hashedPassword = "!";
      shell = pkgs.bashInteractive;
      home = "/var/lib/yesi";
      openssh.authorizedKeys.keys = roleKeys "admin" cfg.adminKeys ++ roleKeys "observer" cfg.observerKeys;
    };
    services.openssh = lib.mkIf (keys != []) {
      extraConfig = ''
        Match User yesi
          AuthorizedKeysFile /etc/ssh/authorized_keys.d/yesi
          AuthorizedKeysCommand none
          AuthenticationMethods publickey
          PubkeyAcceptedAlgorithms ssh-ed25519,rsa-sha2-512,rsa-sha2-256
          PasswordAuthentication no
          KbdInteractiveAuthentication no
          PermitTTY no
          PermitUserRC no
          DisableForwarding yes
        Match all
      '';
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
        ExecStart = "${cfg.package}/bin/yesid serve-linux --state-dir /var/lib/yesi --config ${lib.escapeShellArg cfg.configFile}";
        Restart = "on-failure";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        DevicePolicy = "closed";
        DeviceAllow = [ "/dev/kvm rw" ];
      };
    };
  };
}
