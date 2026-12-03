# Disposable NixOS node for the installed Linux staging acceptance check.
#
# This module boots the real package and service module with a synthetic
# notes app, a loopback-only GitHub App/archive fixture and one preprovisioned
# volume. It never contains a live credential, production route or public
# listener. The flake check (installed-staging-vm.nix) and the acceptance
# runner both import this node definition so they exercise the same service.
{ pkgs, yesiPackage, builderPackage, runtimePackage }:
{ lib, ... }:
let
  fixtureRoot = "/run/yesi-fixture";
  stateDir = "/var/lib/yesi";
  volumeID = "db78badf-7fe7-402b-8cb0-48ccdb29db3e";
  volumePath = "/var/lib/yesi-volumes/notes.ext4";
  targetSystem = pkgs.stdenv.hostPlatform.system;
  repository = { id = 2; installation = 3; name = "fixture/notes"; };

  # Placeholder public keys only: they let the service module render one
  # restricted forced-command entry per role. The fixture setup replaces the
  # key material of each entry with a disposable identity generated inside the
  # VM, so no client private key exists outside that VM or in this repository.
  adminKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICvrjNP34g8ophl4jZ1Q6ornTtemlpq/wZXM5jedawFh placeholder-admin";
  observerKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGULuzRvS0VjOGCcHIU+mJFLBQAWt098/ZXjurVRfGdV placeholder-observer";

  acceptanceConfig = pkgs.writeText "yesi-installed-acceptance.json" (builtins.toJSON {
    fixture_root = fixtureRoot;
    volume_path = volumePath;
    volume_id = volumeID;
    state_dir = stateDir;
    runtime_socket = "/run/yesi-runtime/control.sock";
    controller_unit = "yesi.service";
    runtime_unit = "yesi-runtime.service";
    hook_listen = "127.0.0.1:18080";
    app_listen = "127.0.0.1:18081";
    hook_host = "hooks.example.test";
    app_host = "notes.example.test";
    operator = "operator";
    operator_home = "/home/operator";
    operator_repo = "/home/operator/fixture-repo";
    admin_alias = "yesi-admin";
    observer_alias = "yesi-observer";
    service_user = "yesi";
    yesi = "${yesiPackage}/bin/yesi";
    yesid = "${yesiPackage}/bin/yesid";
    daemon_exe = "${yesiPackage}/bin/yesid";
    deliver = "${./installed-deliver.py}";
    app_request = "${./installed-app-request.py}";
    python = "${pkgs.python3}/bin/python3";
    sqlite = "${lib.getBin pkgs.sqlite}/bin/sqlite3";
    debugfs = "${lib.getBin pkgs.e2fsprogs}/bin/debugfs";
    fixture_password_file = "${fixtureRoot}/notes-password";
    webhook_secret = "${fixtureRoot}/webhook-secret";
    requests = "${fixtureRoot}/requests";
    head = "${fixtureRoot}/head";
    commits = "${fixtureRoot}/commits.json";
    tarballs = "${fixtureRoot}/tarballs";
    artifacts = "${stateDir}/artifacts";
    repository = repository;
    target_system = targetSystem;
    build_timeout_seconds = 2400;
    ready_timeout_seconds = 900;
  });

  fixtureSetup = pkgs.writeShellApplication {
    name = "yesi-installed-fixture-setup";
    runtimeInputs = with pkgs; [
      bash coreutils openssl openssh git gnused gnugrep (lib.getBin e2fsprogs) util-linux
    ];
    text = builtins.readFile ./installed-notes-fixture.sh;
  };
in {
  imports = [ ../../nix/module.nix ];

  users.users.operator = {
    isNormalUser = true;
    createHome = true;
  };

  environment.systemPackages = with pkgs; [ git openssh python3 (lib.getBin sqlite) (lib.getBin e2fsprogs) ];

  services.openssh.enable = true;

  # The provider keeps its fixed GitHub hostnames; only this node maps them to
  # the loopback fixture and trusts the fixture certificate.
  networking.hosts."127.0.0.1" = [ "api.github.com" "codeload.github.com" ];

  services.yesi = {
    enable = true;
    package = yesiPackage;
    configFile = "${fixtureRoot}/config.json";
    adminKeys = [ adminKey ];
    observerKeys = [ observerKey ];
    guests = {
      enable = true;
      repositoryID = repository.id;
      builderPackage = builderPackage;
      runtimePackage = runtimePackage;
      volumeID = volumeID;
      volumePath = volumePath;
      fixturePasswordFile = "${fixtureRoot}/notes-password";
    };
  };

  systemd.services.yesi-fixture-setup = {
    description = "Provision the disposable yesi acceptance fixture";
    wantedBy = [ "multi-user.target" ];
    # Both yesi units and the loopback API fixture need the private config,
    # snapshots and volume before they start. `before`/`requiredBy` also order
    # the module's runtime unit without redefining it here.
    before = [ "yesi.service" "yesi-runtime.service" ];
    requiredBy = [ "yesi.service" "yesi-runtime.service" ];
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      RuntimeDirectory = "yesi-fixture";
      RuntimeDirectoryMode = "0755";
      UMask = "0077";
    };
    script = ''
      exec ${fixtureSetup}/bin/yesi-installed-fixture-setup \
        --root ${fixtureRoot} \
        --volume ${volumePath} \
        --volume-id ${volumeID} \
        --notes-source ${../../examples/notes} \
        --target-system ${targetSystem} \
        --authorized-keys /etc/ssh/authorized_keys.d/yesi \
        --service-user yesi \
        --operator operator \
        --operator-home /home/operator \
        --acceptance-config ${acceptanceConfig}
    '';
  };

  systemd.services.yesi-fixture-github = {
    description = "Loopback-only GitHub App and archive fixture";
    wantedBy = [ "multi-user.target" ];
    requires = [ "yesi-fixture-setup.service" ];
    after = [ "yesi-fixture-setup.service" ];
    serviceConfig = {
      ExecStart = "${pkgs.python3}/bin/python3 ${./installed-github-fixture.py} " +
        "--root ${fixtureRoot} --repo fixture/notes --repo-id 2 --installation 3 " +
        "--cert ${fixtureRoot}/api-cert.pem --key ${fixtureRoot}/api-key.pem";
      Restart = "on-failure";
      RestartSec = "200ms";
      UMask = "0077";
    };
  };

  systemd.services.yesi = {
    requires = [ "yesi-fixture-setup.service" "yesi-fixture-github.service" ];
    after = [ "yesi-fixture-setup.service" "yesi-fixture-github.service" ];
    environment.SSL_CERT_FILE = "${fixtureRoot}/api-cert.pem";
  };
}
