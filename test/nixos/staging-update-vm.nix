# The package has fixture version metadata; the controller is the real yesid.
{ pkgs, yesiPackage, fixtureRevision }:
let
  controllerConfig = pkgs.writeText "yesi-vm-synthetic-config.json" (builtins.toJSON {
    state_dir = "/var/lib/yesi";
    github_app_id = 1;
    repository = { id = 2; installation_id = 3; name = "fixture/notes"; };
    github_private_key_file = "/run/yesi-fixture/github-key.pem";
    webhook_secret_file = "/run/yesi-fixture/webhook-secret";
    builder_launcher = "${pkgs.coreutils}/bin/false";
    runtime_launcher = "${pkgs.coreutils}/bin/false";
    target_system = pkgs.stdenv.hostPlatform.system;
    hook_host = "hooks.example.test";
    app_host = "notes.example.test";
    hook_listen = "127.0.0.1:18080";
    app_listen = "127.0.0.1:18081";
  });
  releaseServer = pkgs.writeText "yesi-fixture-release-server.py" ''
    import http.server, ssl
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            with open('/run/yesi-fixture/requests', 'a') as log:
                log.write(self.command + ' ' + self.path + '\n')
            if self.path != '/repos/TUGTEN/yesi/releases/latest' or self.headers.get('Authorization'):
                self.send_error(400)
                return
            body = b'{"tag_name":"v1.5.0","draft":false,"prerelease":false}'
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
    server = http.server.HTTPServer(('127.0.0.1', 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain('/run/yesi-fixture/release-cert.pem', '/run/yesi-fixture/release-key.pem')
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
  '';
in pkgs.testers.runNixOSTest {
  name = "yesi-staging-update-vm";
  nodes.machine = {
    imports = [ ../../nix/module.nix ];
    services.yesi = { enable = true; package = yesiPackage; configFile = "/run/yesi-fixture/config.json"; };
    users.users.operator = { isNormalUser = true; };
    networking.hosts."127.0.0.1" = [ "api.github.com" ];
    systemd.services.yesi-fixture-setup = {
      serviceConfig = { Type = "oneshot"; RemainAfterExit = true; RuntimeDirectory = "yesi-fixture"; UMask = "0077"; };
      path = [ pkgs.openssl ];
      script = ''
        cd /run/yesi-fixture
        install -o yesi -g yesi -m 0400 ${controllerConfig} config.json
        openssl genrsa -out github-key.pem 2048
        printf '%s\n' synthetic-webhook-secret-only-for-offline-vm > webhook-secret
        chown yesi:yesi github-key.pem webhook-secret
        openssl req -x509 -newkey rsa:2048 -noenc -keyout release-key.pem -out release-cert.pem -days 7 \
          -subj /CN=api.github.com -addext subjectAltName=DNS:api.github.com
        chmod 644 release-cert.pem
      '';
    };
    systemd.services.yesi = {
      requires = [ "yesi-fixture-setup.service" ];
      after = [ "yesi-fixture-setup.service" ];
    };
    systemd.services.release-fixture = {
      requires = [ "yesi-fixture-setup.service" ];
      after = [ "yesi-fixture-setup.service" ];
      wantedBy = [ "multi-user.target" ];
      serviceConfig.ExecStart = "${pkgs.python3}/bin/python3 ${releaseServer}";
    };
  };
  testScript = ''
    import json

    machine.start()
    machine.wait_for_unit('yesi.service')
    machine.wait_until_succeeds('test -S /var/lib/yesi/admin.sock && test -S /var/lib/yesi/observer.sock')
    machine.wait_for_open_port(443)
    machine.succeed("runuser -u yesi -- test -r /var/lib/yesi/control.db")
    # Fixture label is intentional: no guest or installed application is implied.
    receipt = '/var/lib/yesi/synthetic-app-receipt'
    machine.succeed("printf '%s\\n' 'SYNTHETIC fixture receipt: generation 7' > " + receipt)
    cli = 'runuser -u operator -- /run/current-system/sw/bin/yesi '
    before_version = machine.succeed(cli + '--version').strip()
    before_daemon_version = machine.succeed('/run/current-system/sw/bin/yesid --version').strip()
    assert before_version == 'yesi 1.4.2 (revision: ${fixtureRevision})', before_version
    assert before_daemon_version == 'yesid 1.4.2 (revision: ${fixtureRevision})', before_daemon_version
    before_generation = machine.succeed('readlink /nix/var/nix/profiles/system; readlink -f /run/current-system').strip()
    before_pid = machine.succeed('systemctl show -p MainPID --value yesi.service').strip()
    before_exe = machine.succeed('readlink -f /proc/' + before_pid + '/exe').strip()
    assert before_exe == '${yesiPackage}/bin/yesid', before_exe
    before_receipt = machine.succeed('cat ' + receipt)
    machine.succeed('test ! -e /run/yesi-fixture/requests')
    result = json.loads(machine.succeed('SSL_CERT_FILE=/run/yesi-fixture/release-cert.pem ' + cli + 'update --json'))
    assert result == {'status': 'available', 'installed': '1.4.2', 'latest': '1.5.0'}, result
    assert machine.succeed('cat /run/yesi-fixture/requests').splitlines() == ['GET /repos/TUGTEN/yesi/releases/latest']
    assert machine.succeed('readlink /nix/var/nix/profiles/system; readlink -f /run/current-system').strip() == before_generation
    assert machine.succeed('systemctl show -p MainPID --value yesi.service').strip() == before_pid
    assert machine.succeed('readlink -f /proc/' + before_pid + '/exe').strip() == before_exe
    assert machine.succeed('cat ' + receipt) == before_receipt
    assert machine.succeed(cli + '--version').strip() == before_version
    assert machine.succeed('/run/current-system/sw/bin/yesid --version').strip() == before_daemon_version
  '';
}
