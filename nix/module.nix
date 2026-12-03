{ config, lib, pkgs, ... }:
let
  cfg = config.services.yesi;
  guests = cfg.guests;
  safeRuntimePath = p: builtins.match "/[A-Za-z0-9_./-]+" p != null
    && !(lib.hasPrefix "/nix/store/" p || lib.hasInfix "/../" p || lib.hasInfix "/./" p || lib.hasInfix "//" p)
    && !(lib.hasSuffix "/.." p || lib.hasSuffix "/." p || lib.hasSuffix "/" p);
  bridge = role: "${cfg.package}/bin/yesid control --socket /var/lib/yesi/${role}.sock";
  roleKeys = role: keys: map (key: ''restrict,command="${bridge role}" ${key}'') keys;
  keyParts = key: builtins.match "(ssh-ed25519|ssh-rsa) ([A-Za-z0-9+/]+=*)([ \t].*)?" key;
  keys = cfg.adminKeys ++ cfg.observerKeys;
  validKey = key: !(lib.hasInfix "\n" key || lib.hasInfix "\r" key) && keyParts key != null;
  keyIDs = map (key: builtins.elemAt (keyParts key) 1) keys;
  runtimePolicy = pkgs.writeText "yesi-runtime.json" (builtins.toJSON {
    version = 1;
    state_dir = "/var/lib/yesi-runtime";
    socket = "/run/yesi-runtime/control.sock";
    image = "${guests.runtimePackage.image}";
    disk = guests.volumePath;
    volume_id = guests.volumeID;
    artifact_dir = "/var/lib/yesi/artifacts";
    app = "notes";
    env = "staging";
    repository_id = guests.repositoryID;
    target_system = pkgs.stdenv.hostPlatform.system;
    app_environment_file = if guests.fixturePasswordFile == null then "" else "/run/yesi-runtime/app.env";
    limits = { cores = 2; memory_mib = 2048; max_disk_bytes = 8 * 1024 * 1024 * 1024;
      max_export_bytes = 128 * 1024 * 1024; max_forward_response_bytes = 262144;
      boot_timeout_seconds = 180; operation_timeout_seconds = 360; forward_timeout_seconds = 15; };
  });
in {
  options.services.yesi = {
    enable = lib.mkEnableOption "the yesi Linux staging controller";
    package = lib.mkOption { type = lib.types.package; description = "Pinned yesi package."; };
    configFile = lib.mkOption { type = lib.types.str; description = "Absolute path to a private runtime JSON configuration outside the Nix store."; };
    guests = {
      enable = lib.mkEnableOption "native KVM guests for the authorized notes/staging volume";
      builderPackage = lib.mkOption { type = lib.types.package; description = "Pinned offline builder and its native guest image."; };
      runtimePackage = lib.mkOption { type = lib.types.package; description = "Pinned private runtime supervisor and native image."; };
      repositoryID = lib.mkOption { type = lib.types.ints.positive; description = "Numeric GitHub repository authorized for this volume."; };
      volumeID = lib.mkOption { type = lib.types.str; description = "Authorized preprovisioned notes/staging ext4 UUID."; };
      volumePath = lib.mkOption { type = lib.types.str; description = "Absolute path of the existing private raw notes/staging disk. Never created by yesi."; };
      fixturePasswordFile = lib.mkOption { type = lib.types.nullOr lib.types.str; default = null; description = "Optional private runtime-only password file enabling the synthetic notes GET/POST fixture."; };
    };
    adminKeys = lib.mkOption { type = lib.types.listOf lib.types.str; default = []; description = "Public keys restricted to the admin control bridge."; };
    observerKeys = lib.mkOption { type = lib.types.listOf lib.types.str; default = []; description = "Public keys restricted to the observer control bridge."; };
  };
  config = lib.mkIf cfg.enable {
    assertions = [
      { assertion = builtins.match "/[A-Za-z0-9_./-]+" cfg.configFile != null && !(lib.hasPrefix "/nix/store/" cfg.configFile); message = "yesi config must be an absolute runtime path outside the Nix store"; }
      { assertion = lib.all validKey keys; message = "yesi SSH keys must be plain single-line public keys"; }
      { assertion = lib.all validKey keys && lib.length (lib.unique keyIDs) == lib.length keys; message = "use a distinct SSH key for each yesi grant"; }
      { assertion = keys == [] || config.services.openssh.enable; message = "configure OpenSSH explicitly before granting yesi SSH roles"; }
    ] ++ lib.optionals guests.enable [
      { assertion = builtins.match "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}" guests.volumeID != null && guests.volumeID != "00000000-0000-0000-0000-000000000000"; message = "yesi guests require a non-null ext4 UUID"; }
      { assertion = safeRuntimePath guests.volumePath && builtins.dirOf guests.volumePath == "/var/lib/yesi-volumes"; message = "yesi volume must be a preprovisioned raw disk in /var/lib/yesi-volumes"; }
      { assertion = guests.fixturePasswordFile == null || safeRuntimePath guests.fixturePasswordFile; message = "yesi fixture password must be in a private runtime file"; }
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
    # The supervisor starts independently, before the daemon has opened its
    # artifact store. Provision only the directories, never an app disk.
    systemd.tmpfiles.rules = lib.optionals guests.enable [
      "d /var/lib/yesi 0700 yesi yesi -"
      "d /var/lib/yesi/artifacts 0700 yesi yesi -"
      "d /var/lib/yesi/build 0700 yesi yesi -"
    ];
    # The supervisor (and hence QEMU) is not in yesi.service's cgroup. An
    # ordinary controller restart must not stop or replace an active writer.
    systemd.services.yesi-runtime = lib.mkIf guests.enable {
      description = "Private notes/staging KVM runtime supervisor";
      wantedBy = [ "multi-user.target" ];
      serviceConfig = {
        User = "yesi"; Group = "yesi"; UMask = "0077";
        StateDirectory = "yesi-runtime"; StateDirectoryMode = "0700";
        RuntimeDirectory = "yesi-runtime"; RuntimeDirectoryMode = "0700";
        ExecStart = "${guests.runtimePackage}/bin/yesi-guest-runtime serve --config /run/yesi-runtime/runtime.json";
        LoadCredential = [ "runtime.json:${runtimePolicy}" ] ++ lib.optional (guests.fixturePasswordFile != null) "notes-password:${guests.fixturePasswordFile}";
        NoNewPrivileges = true; ProtectSystem = "strict"; ProtectHome = true; PrivateTmp = true;
        DevicePolicy = "closed"; DeviceAllow = [ "/dev/kvm rw" ];
        ReadWritePaths = [ "-/var/lib/yesi-volumes" ];
        RestrictAddressFamilies = [ "AF_UNIX" ];
        KillMode = "mixed"; TimeoutStopSec = 90; Restart = "on-failure";
        TasksMax = 128; MemoryMax = "3G"; CPUQuota = "225%";
      };
      preStart = ''
        # LoadCredential may expose 0440 plus an ACL. Keep the supervisor's
        # private-file policy; hand it a service-owned copy in the 0700 run dir.
        install -m 0400 "$CREDENTIALS_DIRECTORY/runtime.json" /run/yesi-runtime/runtime.json
      '' + lib.optionalString (guests.fixturePasswordFile != null) ''
        # Reject multiline or shell/environment-file metacharacters. No
        # password ever appears in the generated unit or its command line.
        file="$CREDENTIALS_DIRECTORY/notes-password"
        [[ $(stat -c %s "$file") -le 256 ]]
        mapfile -t lines < "$file"
        [[ ''${#lines[@]} == 1 && ''${lines[0]} =~ ^[A-Za-z0-9._+-]{8,128}$ ]]
        printf 'YESI_FIXTURE_WRITE=1\nYESI_FIXTURE_PASSWORD=%s\n' "''${lines[0]}" > /run/yesi-runtime/app.env
      '';
    };
    systemd.services.yesi = {
      description = "yesi staging controller";
      wantedBy = [ "multi-user.target" ];
      after = [ "network.target" ] ++ lib.optional guests.enable "yesi-runtime.service";
      wants = lib.optional guests.enable "yesi-runtime.service";
      environment = lib.mkIf guests.enable {
        YESI_GUEST_BUILDER = "${guests.builderPackage}/bin/yesi-guest-builder";
        YESI_GUEST_VOLUME_ID = guests.volumeID;
        YESI_GUEST_REPOSITORY_ID = toString guests.repositoryID;
      };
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
        # Controller plus at most one native 3-vCPU, 4 GiB builder. The
        # runtime VM lives in its own independently bounded cgroup.
        MemoryMax = lib.mkIf guests.enable "6G";
        CPUQuota = lib.mkIf guests.enable "350%";
        TasksMax = lib.mkIf guests.enable 256;
      };
    };
  };
}
