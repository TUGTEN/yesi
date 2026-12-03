# RED nspawn node for the installed boundary: the packaged yesid runs under the
# real NixOS module, while the builder and runtime guest packages are absent.
# Drive it with container-installed.sh; it is not a QEMU test.
{ pkgs, yesiPackage, targetSystem ? pkgs.stdenv.hostPlatform.system }:
let
  commit = "0123456789012345678901234567890123456789";
  fixtureDir = "/run/yesi-fixture";
  testDir = "/var/lib/yesi-red";
  # Absent guest packages, not a test driver: the installed launcher seam must
  # fail at exec rather than be replaced by an in-process fixture.
  builderLauncher = "/run/yesi/guest/builder";
  runtimeLauncher = "/run/yesi/guest/runtime";
  controllerConfig = pkgs.writeText "yesi-container-installed-config.json" (builtins.toJSON {
    state_dir = "/var/lib/yesi";
    github_app_id = 1;
    repository = { id = 2; installation_id = 3; name = "fixture/notes"; };
    github_private_key_file = "${fixtureDir}/github-key.pem";
    webhook_secret_file = "${fixtureDir}/webhook-secret";
    builder_launcher = builderLauncher;
    runtime_launcher = runtimeLauncher;
    target_system = targetSystem;
    hook_host = "hooks.example.test";
    app_host = "notes.example.test";
    hook_listen = "127.0.0.1:18080";
    app_listen = "127.0.0.1:18081";
  });
  apiFixture = pkgs.writeText "yesi-container-github-fixture.py" ''
    import io, json, ssl, tarfile
    import http.server
    from datetime import datetime, timedelta, timezone

    COMMIT = "${commit}"
    REQUESTS = "${fixtureDir}/requests"

    def log(line):
        with open(REQUESTS, "a") as f:
            f.write(line + "\n")

    def archive():
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tar:
            directory = tarfile.TarInfo("notes")
            directory.type = tarfile.DIRTYPE
            directory.mode = 0o755
            tar.addfile(directory)
            for name, data in (
                ("notes/flake.nix", b"{ outputs = { self }: {}; }\n"),
                ("notes/flake.lock", b"{ \"nodes\": {}, \"root\": \"root\", \"version\": 7 }\n"),
                ("notes/go.mod", b"module fixture/notes\n\ngo 1.22\n"),
            ):
                info = tarfile.TarInfo(name)
                info.size = len(data)
                info.mode = 0o644
                tar.addfile(info, io.BytesIO(data))
        return buf.getvalue()

    TGZ = archive()

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def reply(self, code, payload):
            body = json.dumps(payload).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):
            log("POST " + self.path)
            if self.path == "/app/installations/3/access_tokens" and self.headers.get("Authorization", "").startswith("Bearer "):
                expires = (datetime.now(timezone.utc) + timedelta(minutes=50)).isoformat().replace("+00:00", "Z")
                self.reply(200, {"token": "fixture-installation-token", "expires_at": expires,
                                 "permissions": {"contents": "read", "metadata": "read"}})
                return
            self.reply(404, {})

        def do_GET(self):
            log("GET " + self.path)
            token = "Bearer fixture-installation-token"
            if self.headers.get("Authorization", "") != token:
                self.reply(401, {})
            elif self.path == "/repos/fixture/notes":
                self.reply(200, {"id": 2, "full_name": "fixture/notes", "fork": False, "default_branch": "main"})
            elif self.path == "/repos/fixture/notes/branches/main":
                self.reply(200, {"protected": True, "commit": {"sha": COMMIT}})
            elif self.path == "/repos/fixture/notes/tarball/" + COMMIT:
                self.send_response(200)
                self.send_header("Content-Type", "application/x-gzip")
                self.send_header("Content-Length", str(len(TGZ)))
                self.end_headers()
                self.wfile.write(TGZ)
            else:
                self.reply(404, {})

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain("${fixtureDir}/api-cert.pem", "${fixtureDir}/api-key.pem")
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
  '';
  probe = pkgs.writeText "yesi-container-installed-probe.py" ''
    import hashlib, hmac, http.client, json, os, pwd, socket, struct, subprocess, sys, time, uuid

    STATE = "/var/lib/yesi"
    FIXTURE = "${fixtureDir}"
    BUILDER_LAUNCHER = "${builderLauncher}"
    RUNTIME_LAUNCHER = "${runtimeLauncher}"
    RESULT, expected_yesid, commit = sys.argv[1], sys.argv[2], sys.argv[3]
    steps = []

    PUSH_BODY = json.dumps({"ref": "refs/heads/main", "before": "0" * 40, "after": commit, "deleted": False,
                            "repository": {"id": 2, "full_name": "fixture/notes", "fork": False},
                            "installation": {"id": 3}}).encode()

    def check(condition, message):
        if not condition:
            raise AssertionError(message)

    def record(name, fn):
        try:
            detail = fn()
            steps.append({"name": name, "ok": True, "detail": str(detail)[:600]})
        except Exception as error:
            steps.append({"name": name, "ok": False, "detail": ("%s: %s" % (type(error).__name__, error))[:900]})

    def request(socket_path, payload, timeout=30):
        client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        client.settimeout(timeout)
        client.connect(socket_path)
        body = json.dumps(payload).encode()
        client.sendall(struct.pack(">I", len(body)) + body)
        data = b""
        while True:
            chunk = client.recv(65536)
            if not chunk:
                break
            data += chunk
        client.close()
        return json.loads(data.decode())

    def admin(verb, **fields):
        return request(os.path.join(STATE, "admin.sock"), dict(version=1, verb=verb, app="notes", **fields))

    def observe(verb, **fields):
        return request(os.path.join(STATE, "observer.sock"), dict(version=1, verb=verb, app="notes", **fields))

    def reason(reply):
        check(not reply.get("ok"), "expected a refusal, got %s" % json.dumps(reply)[:300])
        return (reply.get("problem") or {}).get("reason", "")

    def http_call(port, method, path, host, body=None, headers=None):
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
        connection.putrequest(method, path, skip_host=True)
        connection.putheader("Host", host)
        for key, value in (headers or {}).items():
            connection.putheader(key, value)
        if body is not None:
            connection.putheader("Content-Length", str(len(body)))
        connection.endheaders()
        if body is not None:
            connection.send(body)
        response = connection.getresponse()
        data = response.read()
        connection.close()
        return response.status, data

    def webhook(signature, host, event, delivery):
        headers = {"X-GitHub-Event": event, "X-GitHub-Delivery": delivery, "Content-Type": "application/json"}
        if signature:
            headers["X-Hub-Signature-256"] = signature
        return http_call(18080, "POST", "/github/webhook", host, PUSH_BODY, headers)

    def requests_log():
        try:
            with open(os.path.join(FIXTURE, "requests")) as handle:
                return handle.read().splitlines()
        except FileNotFoundError:
            return []

    def wait_for_sockets():
        deadline = time.time() + 120
        while time.time() < deadline:
            if all(os.path.exists(os.path.join(STATE, name)) for name in ("admin.sock", "observer.sock")):
                return "control sockets present"
            time.sleep(0.5)
        raise AssertionError("control sockets never appeared")

    def booted_container():
        with open("/proc/1/comm") as handle:
            init = handle.read().strip()
        check(init == "systemd", "pid 1 is %s" % init)
        check(os.path.isdir("/run/systemd/system"), "no systemd runtime directory")
        return "systemd is pid 1"

    def network_isolated():
        with open("/proc/net/dev") as handle:
            interfaces = [line.split(":")[0].strip() for line in handle if ":" in line]
        check(interfaces == ["lo"], "unexpected interfaces: %s" % interfaces)
        return "only the loopback interface exists"

    def no_host_mounts():
        with open("/proc/mounts") as handle:
            lines = handle.read().splitlines()
        leaked = [line for line in lines if "/Users/" in line or "/home/" in line]
        check(leaked == [], "host mounts leaked: %s" % leaked)
        return "no home or host export is mounted in the container"

    def no_failed_units():
        failed = subprocess.run(["systemctl", "--failed", "--no-legend", "--plain"],
                                capture_output=True, text=True, check=True).stdout.strip()
        check(failed == "", "failed units: %s" % failed.replace("\n", "; "))
        return "no failed systemd units after the installed daemon started"

    def service_identity():
        wait_for_sockets()
        def show(field):
            return subprocess.run(["systemctl", "show", "-p", field, "--value", "yesi.service"],
                                  capture_output=True, text=True, check=True).stdout.strip()
        state, pid = show("ActiveState"), int(show("MainPID") or 0)
        check(state == "active", "service state %s" % state)
        check(pid > 1, "service has no main process")
        uid = pwd.getpwnam("yesi").pw_uid
        check(os.stat("/proc/%d" % pid).st_uid == uid, "service is not the yesi identity")
        executable = os.readlink("/proc/%d/exe" % pid)
        check(executable == expected_yesid, "service executable %s" % executable)
        return "%s as uid %d" % (executable, uid)

    def state_private():
        info = os.stat(STATE)
        check(info.st_mode & 0o077 == 0, "state directory is not private: %o" % info.st_mode)
        database = os.stat(os.path.join(STATE, "control.db"))
        check(database.st_mode & 0o077 == 0, "control database is not private")
        return "state mode %o" % (info.st_mode & 0o777)

    def control_sockets():
        for name in ("admin.sock", "observer.sock"):
            info = os.lstat(os.path.join(STATE, name))
            check((info.st_mode & 0o170000) == 0o140000, "%s is not a socket" % name)
            check(info.st_mode & 0o077 == 0, "%s is not private: %o" % (name, info.st_mode))
            check(info.st_uid == pwd.getpwnam("yesi").pw_uid, "%s is not owned by yesi" % name)
        return "admin and observer are private sockets owned by yesi"

    def observer_before_enroll():
        value = reason(observe("status"))
        check(value == "not_found", "unexpected pre-enrollment status %s" % value)
        return value

    def observer_cannot_enroll():
        value = reason(observe("enroll", repo="fixture/notes"))
        check(value == "unauthorized", "observer enrollment reason %s" % value)
        return value

    def admin_enroll():
        reply = admin("enroll", repo="fixture/notes")
        check(reply.get("ok"), "enrollment failed: %s" % json.dumps(reply)[:300])
        status = observe("status")
        check(status.get("ok"), "status after enrollment failed")
        app = status["status"]["app"]
        check(app["repository"]["id"] == 2 and app["repository"]["name"] == "fixture/notes", json.dumps(app))
        check("build_failure" not in status["status"], "enrollment started a build")
        desired = status["status"]["environments"][0].get("desired_commit", "")
        check(desired == "", "enrollment advanced desired to %s" % desired)
        return "repository 2 enrolled without a build"

    def unsigned_push_rejected():
        status, _ = webhook(None, "hooks.example.test", "push", str(uuid.uuid4()))
        check(status == 401, "unsigned delivery status %d" % status)
        return status

    def wrong_host_rejected():
        digest = hmac.new(secret, PUSH_BODY, hashlib.sha256).hexdigest()
        status, _ = webhook("sha256=" + digest, "attacker.example.test", "push", str(uuid.uuid4()))
        check(status == 404, "wrong-host delivery status %d" % status)
        return status

    def signed_push_accepted():
        digest = hmac.new(secret, PUSH_BODY, hashlib.sha256).hexdigest()
        status, body = webhook("sha256=" + digest, "hooks.example.test", "push", str(uuid.uuid4()))
        check(status == 202, "signed delivery status %d body %r" % (status, body[:200]))
        return status

    def push_resolved_and_fetched():
        deadline = time.time() + 120
        wanted = "GET /repos/fixture/notes/tarball/" + commit
        while time.time() < deadline:
            lines = requests_log()
            if wanted in lines:
                check(any(line.startswith("POST /app/installations/3/access_tokens") for line in lines),
                      "controller never exchanged an installation token")
                check("GET /repos/fixture/notes/branches/main" in lines, "controller never verified protected main")
                return "installation token, protected main and archive fetched before the guest build"
            time.sleep(0.5)
        raise AssertionError("controller did not reach the source fetch: %s" % requests_log()[-6:])

    def build_failed_at_absent_launcher():
        reply = observe("wait_build", commit=commit, timeout_ms=180000)
        value = reason(reply)
        check(value == "build_failed", "build outcome %s" % json.dumps(reply)[:300])
        check((reply.get("problem") or {}).get("message") == "build failed", json.dumps(reply)[:300])
        return "build stopped at the guest seam after source fetch"

    def status_reports_build_failure():
        status = observe("status")
        check(status.get("ok"), "status failed")
        failure = status["status"].get("build_failure") or {}
        check(failure.get("reason") == "build_failed", "build failure %s" % json.dumps(failure)[:200])
        staging = status["status"]["environments"][0]
        check("current" not in staging, "an app was active without a guest")
        return failure.get("message", "")[:200]

    def no_candidate_or_receipt():
        artifacts = sorted(os.listdir(os.path.join(STATE, "artifacts")))
        check(artifacts == [], "unexpected artifacts: %s" % artifacts)
        runtime = [name for name in sorted(os.listdir(os.path.join(STATE, "runtime"))) if name != "writer.lock"]
        check(runtime == [], "unexpected runtime state: %s" % runtime)
        return "no artifact, no receipt, no runtime state"

    def app_route_unavailable():
        status, _ = http_call(18081, "GET", "/version", "notes.example.test")
        check(status == 503, "unbuilt app route status %d" % status)
        status, _ = http_call(18081, "GET", "/version", "attacker.example.test")
        check(status == 404, "wrong-host app route status %d" % status)
        return "503 on the installed app host, 404 otherwise"

    def store_is_read_only():
        try:
            with open("/nix/store/.yesi-container-probe", "w") as handle:
                handle.write("x")
        except OSError as error:
            check(error.errno in (30, 13), "unexpected store write error %s" % error)
            return "store write refused with errno %d" % error.errno
        raise AssertionError("store was writable")

    def guest_packages_absent():
        for path in (BUILDER_LAUNCHER, RUNTIME_LAUNCHER):
            check(not os.path.exists(path), "guest package present at %s" % path)
        return "builder and runtime launcher paths are absent"

    with open(os.path.join(FIXTURE, "webhook-secret"), "rb") as handle:
        secret = handle.read().strip()

    record("booted_container", booted_container)
    record("no_failed_units", no_failed_units)
    record("network_isolated", network_isolated)
    record("no_host_mounts", no_host_mounts)
    record("service_identity", service_identity)
    record("state_private", state_private)
    record("control_sockets", control_sockets)
    record("observer_before_enroll", observer_before_enroll)
    record("observer_cannot_enroll", observer_cannot_enroll)
    record("admin_enroll", admin_enroll)
    record("unsigned_push_rejected", unsigned_push_rejected)
    record("wrong_host_rejected", wrong_host_rejected)
    record("signed_push_accepted", signed_push_accepted)
    record("push_resolved_and_fetched", push_resolved_and_fetched)
    record("build_failed_at_absent_launcher", build_failed_at_absent_launcher)
    record("status_reports_build_failure", status_reports_build_failure)
    record("no_candidate_or_receipt", no_candidate_or_receipt)
    record("app_route_unavailable", app_route_unavailable)
    record("store_is_read_only", store_is_read_only)
    record("guest_packages_absent", guest_packages_absent)

    result = {"ok": all(step["ok"] for step in steps), "commit": commit, "steps": steps}
    with open(RESULT, "w") as handle:
        json.dump(result, handle, indent=1)
    for step in steps:
        print(("PASS " if step["ok"] else "FAIL ") + step["name"] + ": " + step["detail"], flush=True)
    sys.exit(0 if result["ok"] else 1)
  '';
in {
  imports = [ ../../nix/module.nix ];

  # A container root has no block device and no boot loader to install.
  fileSystems."/" = { device = "/dev/root"; fsType = "ext4"; };
  boot.loader.grub.enable = false;

  services.yesi = {
    enable = true;
    package = yesiPackage;
    configFile = "${fixtureDir}/config.json";
  };

  environment.systemPackages = [ pkgs.python3 ];
  documentation.enable = false;
  system.stateVersion = "24.11";

  networking.hosts."127.0.0.1" = [ "api.github.com" ];

  systemd.services.yesi = {
    requires = [ "yesi-fixture-setup.service" "yesi-github-fixture.service" ];
    after = [ "yesi-fixture-setup.service" "yesi-github-fixture.service" ];
    environment.SSL_CERT_FILE = "${fixtureDir}/api-cert.pem";
  };

  systemd.services.yesi-fixture-setup = {
    wantedBy = [ "multi-user.target" ];
    before = [ "yesi.service" "yesi-github-fixture.service" ];
    serviceConfig = { Type = "oneshot"; RemainAfterExit = true; RuntimeDirectory = "yesi-fixture"; UMask = "0077"; };
    path = [ pkgs.openssl pkgs.coreutils ];
    script = ''
      cd ${fixtureDir}
      install -o yesi -g yesi -m 0400 ${controllerConfig} config.json
      openssl genrsa -out github-key.pem 2048
      printf '%s\n' synthetic-webhook-secret-only-for-container-red > webhook-secret
      openssl req -x509 -newkey rsa:2048 -noenc -keyout api-key.pem -out api-cert.pem -days 2 \
        -subj /CN=api.github.com -addext subjectAltName=DNS:api.github.com \
        -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,digitalSignature,keyCertSign
      touch requests
      chown yesi:yesi github-key.pem webhook-secret
      chmod 0600 api-key.pem
      chmod 0644 api-cert.pem requests
    '';
  };

  systemd.services.yesi-github-fixture = {
    wantedBy = [ "multi-user.target" ];
    requires = [ "yesi-fixture-setup.service" ];
    after = [ "yesi-fixture-setup.service" ];
    serviceConfig = { ExecStart = "${pkgs.python3}/bin/python3 ${apiFixture}"; Restart = "on-failure"; };
  };

  # The probe runs as the unprivileged service identity that owns the control
  # sockets; a root unit powers the container off so the runner can read results.
  systemd.services.yesi-red-probe = {
    wantedBy = [ "multi-user.target" ];
    after = [ "yesi.service" "yesi-github-fixture.service" ];
    serviceConfig = {
      Type = "oneshot";
      User = "yesi";
      Group = "yesi";
      StateDirectory = "yesi-red";
      StateDirectoryMode = "0700";
      TimeoutStartSec = 600;
      ExecStart = "${pkgs.python3}/bin/python3 ${probe} ${testDir}/result.json ${yesiPackage}/bin/yesid ${commit}";
    };
  };

  systemd.services.yesi-red-finish = {
    wantedBy = [ "multi-user.target" ];
    after = [ "yesi-red-probe.service" ];
    serviceConfig = { Type = "oneshot"; ExecStart = "${pkgs.systemd}/bin/systemctl poweroff --no-block"; };
  };
}
