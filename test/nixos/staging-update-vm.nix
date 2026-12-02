# Call with a package built from the same source at version 1.4.2 and a full revision.
{ pkgs, yesiPackage }:
let
  fixtureDaemon = pkgs.writeText "yesi-synthetic-daemon.py" ''
    import pathlib, time
    pathlib.Path('/var/lib/yesi/synthetic-app-receipt').write_text('SYNTHETIC fixture app receipt: generation 7\n')
    while True:
        time.sleep(60)
  '';
  releaseServer = pkgs.writeText "yesi-fixture-release-server.py" ''
    import http.server, ssl
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != '/repos/TUGTEN/yesi/releases/latest':
                self.send_error(404)
                return
            body = b'{"tag_name":"v1.5.0","draft":false,"prerelease":false}'
            self.send_response(200)
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
    server = http.server.HTTPServer(('127.0.0.1', 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain('/tmp/fixture-cert.pem', '/tmp/fixture-key.pem')
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
  '';
in pkgs.testers.runNixOSTest {
  name = "yesi-staging-update-vm";
  nodes.machine = { lib, ... }: {
    imports = [ ../../nix/module.nix ];
    services.yesi = { enable = true; package = yesiPackage; configFile = "/run/yesi/config.json"; };
    # This is explicitly not a guest-isolation or real controller proof.
    systemd.services.yesi.serviceConfig.ExecStart = lib.mkForce "${pkgs.python3}/bin/python3 ${fixtureDaemon}";
    users.users.operator = { isNormalUser = true; };
    networking.hosts."127.0.0.1" = [ "api.github.com" ];
    environment.systemPackages = [ pkgs.openssl ];
  };
  testScript = ''
    import json
    machine.start()
    machine.wait_for_unit('yesi.service')
    machine.wait_until_succeeds('test -s /var/lib/yesi/synthetic-app-receipt')
    machine.succeed("openssl req -x509 -newkey rsa:2048 -nodes -keyout /tmp/fixture-key.pem -out /tmp/fixture-cert.pem -days 1 -subj '/CN=api.github.com' -addext 'subjectAltName=DNS:api.github.com' >/dev/null 2>&1")
    machine.succeed('chmod 644 /tmp/fixture-cert.pem')
    machine.succeed('systemd-run --unit=release-fixture ${pkgs.python3}/bin/python3 ${releaseServer}')
    machine.wait_for_open_port(443)
    before_generation = machine.succeed('readlink -f /run/current-system').strip()
    before_pid = machine.succeed('systemctl show -p MainPID --value yesi').strip()
    before_exe = machine.succeed('readlink -f /proc/' + before_pid + '/exe').strip()
    before_receipt = machine.succeed('cat /var/lib/yesi/synthetic-app-receipt').strip()
    before_daemon_version = machine.succeed('yesid --version').strip()
    before_version = machine.succeed('su -s /bin/sh operator -c "yesi --version"').strip()
    assert before_version.startswith('yesi 1.4.2 '), before_version
    result = json.loads(machine.succeed('su -s /bin/sh operator -c "SSL_CERT_FILE=/tmp/fixture-cert.pem yesi update --json"'))
    assert result == {'status': 'available', 'installed': '1.4.2', 'latest': '1.5.0'}, result
    assert machine.succeed('readlink -f /run/current-system').strip() == before_generation
    assert machine.succeed('systemctl show -p MainPID --value yesi').strip() == before_pid
    assert machine.succeed('readlink -f /proc/' + before_pid + '/exe').strip() == before_exe
    assert machine.succeed('cat /var/lib/yesi/synthetic-app-receipt').strip() == before_receipt
    assert machine.succeed('su -s /bin/sh operator -c "yesi --version"').strip() == before_version
    assert machine.succeed('yesid --version').strip() == before_daemon_version
  '';
}
