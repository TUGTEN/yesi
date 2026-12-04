#!/usr/bin/env python3
"""Acceptance assertions for the installed Linux staging service.

This is the single assertion sequence for the disposable NixOS fixture. It
speaks only to the installed system: the packaged yesi/yesid binaries, the
restricted SSH control bridges, the loopback webhook/app listeners, the
runtime supervisor's private inspect socket, and root-readable process,
cgroup and (stopped) disk state. It never imports a Go test driver, never
injects a launcher, and never contacts a live GitHub host.

Usage inside an environment provisioned from test/nixos/installed-node.nix:

    python3 installed-acceptance.py --local --quick
    python3 installed-acceptance.py --local --full
    python3 installed-acceptance.py --local --full --config /run/yesi-fixture/acceptance-config.json

test/nixos/installed-staging-vm.nix calls `run_node(machine, mode)`, which
wraps the test driver's `machine.execute` as the same
`run(command, timeout) -> (code, output)` callable.

Quick covers slice 1: enrollment alone builds nothing, then an eligible A push
produces one tested linux_guest export, the exact active receipt and a private
/version equal to A, with the builder reaped. Full additionally covers the
warm B switch, the duplicate B delivery, the failed C build, a systemd restart
of the controller, a planned runtime stop with offline disk verification, the
replacement boot that keeps B, and then the three blocked recovery inputs,
each started from the retained stopped checkpoint.
"""
import argparse
import json
import os
import re
import shlex
import subprocess
import time

RECEIPT_KEYS = ("operation_id", "app", "env", "commit", "digest", "generation", "phase")
COMMIT = re.compile(r"^[0-9a-f]{40}$")
DIGEST = re.compile(r"^sha256:[0-9a-f]{64}$")
STAGING = "staging"
SCRATCH = re.compile(r"^/var/lib/yesi-installed-acceptance\.[A-Za-z0-9]+$")


class Failure(AssertionError):
    pass


def receipt_fields(value):
    return {key: value.get(key) for key in RECEIPT_KEYS}


class Installed:
    def __init__(self, run, cfg, mode):
        self.run = run
        self.cfg = cfg
        self.mode = mode
        self.scratch = None
        self.commits = {}
        self.requests_enroll = 0
        self.started = time.time()
        self.a = self.b = self.c = ""
        self.receipt_a = None
        self.receipt_b = None
        self.inspect_a = None
        self.inspect_b = None
        self.stopped_volume_hash = None
        self.stopped_state_hash = None

    # -- execution helpers -------------------------------------------------

    def sh(self, cmd, expect=0, timeout=600, label=None):
        code, output = self.run(cmd, timeout)
        if code != expect:
            raise Failure("%s: exit %d, wanted %d\n%s\n%s" % (
                label or cmd, code, expect, cmd, output.strip()))
        return output

    def clean(self, path):
        return shlex.quote(path)

    def read_file(self, path):
        return self.sh("cat %s" % self.clean(path))

    def write_file(self, path, content):
        # The assertions run on the test driver or locally; this always writes
        # inside the node so debugfs and yesid see the same filesystem.
        self.sh("umask 077 && cat > %s <<'YESI_ACCEPTANCE_EOF'\n%s\nYESI_ACCEPTANCE_EOF" % (
            self.clean(path), content.rstrip("\n")))

    def operator(self, script, expect=0, timeout=120, label=None):
        cmd = "runuser -u %s -- env HOME=%s sh -ec %s" % (
            self.cfg["operator"], self.clean(self.cfg["operator_home"]), shlex.quote(script))
        return self.sh(cmd, expect=expect, timeout=timeout, label=label or script)

    def cli(self, args, expect=0, timeout=1800):
        script = "cd %s && exec %s %s" % (
            self.clean(self.cfg["operator_repo"]), self.clean(self.cfg["yesi"]),
            " ".join(shlex.quote(a) for a in args))
        code, output = self.run(
            "runuser -u %s -- env HOME=%s sh -ec %s" % (
                self.cfg["operator"], self.clean(self.cfg["operator_home"]), shlex.quote(script)),
            timeout)
        if code != expect:
            raise Failure("yesi %s: exit %d, wanted %d\n%s" % (
                " ".join(args), code, expect, output.strip()))
        return output

    def cli_json(self, args, expect=0, timeout=1800):
        output = self.cli(args + ["--json"], expect=expect, timeout=timeout)
        lines = [line for line in output.splitlines() if line.strip()]
        if len(lines) != 1:
            raise Failure("expected one JSON reply for %s, got:\n%s" % (" ".join(args), output.strip()))
        try:
            return json.loads(lines[0])
        except ValueError:
            raise Failure("invalid JSON reply for %s:\n%s" % (" ".join(args), lines[0]))

    def deliver(self, delivery, commit, expect=202, host=None, path=None, bad_signature=False):
        command = [
            self.cfg["python"], self.cfg["deliver"],
            "--secret", self.cfg["webhook_secret"],
            "--delivery", delivery, "--commit", commit, "--expect", str(expect),
        ]
        if host is not None:
            command += ["--host", host]
        if path is not None:
            command += ["--url", "http://127.0.0.1:18080" + path]
        if bad_signature:
            command += ["--bad-signature"]
        return self.sh(" ".join(shlex.quote(a) for a in command), label="deliver " + delivery)

    def app_request(self, path, host=None, method="GET", auth=True):
        # The helper reads the fixture password inside the VM, so the value
        # never appears in argv, the environment or this log.
        command = [
            self.cfg["python"], self.cfg["app_request"],
            "--host", host or self.cfg["app_host"],
            "--url", "http://%s%s" % (self.cfg["app_listen"], path),
            "--method", method,
        ]
        if auth:
            command += ["--password-file", self.cfg["fixture_password_file"]]
        else:
            command += ["--anonymous"]
        code, output = self.run(" ".join(shlex.quote(a) for a in command), 60)
        if code != 0:
            return "000", output
        body, _, status = output.rstrip("\n").rpartition("\n")
        if not status.startswith("status="):
            raise Failure("app request helper did not report a status: %r" % output)
        return status[len("status="):], body

    # -- fixture observations ---------------------------------------------

    def load_commits(self):
        self.commits = json.loads(self.read_file(self.cfg["commits"]))
        if sorted(self.commits) != ["a", "b", "c"]:
            raise Failure("fixture commits are incomplete: %s" % self.commits)
        for name, sha in self.commits.items():
            if not COMMIT.match(sha):
                raise Failure("invalid fixture commit %s=%r" % (name, sha))
        self.a, self.b, self.c = self.commits["a"], self.commits["b"], self.commits["c"]
        if len({self.a, self.b, self.c}) != 3:
            raise Failure("fixture commits are not distinct")

    def set_head(self, commit):
        self.sh("printf '%%s\\n' %s > %s" % (self.clean(commit), self.clean(self.cfg["head"])))

    def requests(self):
        code, output = self.run("cat %s 2>/dev/null || true" % self.clean(self.cfg["requests"]), 60)
        if code != 0:
            raise Failure("cannot read the fixture request log:\n%s" % output)
        return [line for line in output.splitlines() if line.strip()]

    def unit_pids(self, unit):
        # A stopped unit has no cgroup directory; that is an empty set, not an error.
        base = "/sys/fs/cgroup/system.slice/" + unit
        code, output = self.run(
            "if test -d %s; then find %s -name cgroup.procs -exec cat {} +; fi" % (
                self.clean(base), self.clean(base)), 60)
        if code != 0:
            raise Failure("cannot inspect the %s cgroup: %s" % (unit, output.strip()))
        return sorted(set(int(value) for value in output.split() if value.isdigit()))

    def qemu_pids(self, unit):
        pids = self.unit_pids(unit)
        if not pids:
            return []
        # NixOS wraps QEMU; Linux truncates its comm to ".qemu-system-aa" on ARM64.
        # Match the executable name instead of the short process label.
        code, output = self.run(
            "for p in %s; do exe=$(readlink /proc/$p/exe 2>/dev/null) || continue; "
            "case ${exe##*/} in qemu-system-*|.qemu-system-*-wrapped) echo $p;; esac; done" %
            " ".join(str(pid) for pid in pids), 60)
        if code != 0:
            raise Failure("cannot inspect processes in %s" % unit)
        return sorted(int(value) for value in output.split() if value.isdigit())

    def assert_builder_gone(self):
        # A launcher must reap its guest before reporting the build; allow only
        # the short window in which the kernel releases the process.
        deadline = time.time() + 30
        while True:
            pids = self.qemu_pids(self.cfg["controller_unit"])
            if not pids:
                return
            if time.time() >= deadline:
                raise Failure("builder guest is still running in %s: %s" % (
                    self.cfg["controller_unit"], pids))
            time.sleep(0.5)

    def assert_single_runtime(self):
        self.assert_builder_gone()
        deadline = time.time() + 30
        while True:
            pids = self.qemu_pids(self.cfg["runtime_unit"])
            if len(pids) == 1:
                return pids[0]
            if time.time() >= deadline:
                raise Failure("expected exactly one runtime guest, found %s" % pids)
            time.sleep(0.5)

    def assert_no_runtime(self):
        pids = self.qemu_pids(self.cfg["runtime_unit"])
        if pids:
            raise Failure("runtime guest is still running: %s" % pids)
        self.assert_builder_gone()

    def inspect(self, allow_absent=False):
        command = ("curl -sS --max-time 10 --unix-socket %s -X POST -w '\\n%%{http_code}' "
                   "http://runtime/v1/inspect") % self.clean(self.cfg["runtime_socket"])
        code, output = self.run(command, 60)
        if code != 0:
            if allow_absent:
                return None
            raise Failure("runtime inspect transport failed:\n%s" % output.strip())
        body, _, status = output.rstrip("\n").rpartition("\n")
        if status == "409":
            if allow_absent:
                return None
            raise Failure("runtime inspect reported no guest")
        if status != "200":
            raise Failure("runtime inspect returned %s:\n%s" % (status, body))
        try:
            reply = json.loads(body)
        except ValueError:
            raise Failure("invalid runtime inspect reply:\n%s" % body)
        for key in ("boot_id", "volume_id", "receipt", "ready", "pid"):
            if key not in reply:
                raise Failure("runtime inspect reply is missing %r: %s" % (key, reply))
        if not isinstance(reply["boot_id"], str) or not reply["boot_id"]:
            raise Failure("runtime inspect boot id is invalid: %s" % reply)
        if reply["volume_id"] != self.cfg["volume_id"]:
            raise Failure("runtime inspect volume %r is not the authorized volume" % reply["volume_id"])
        if not isinstance(reply["receipt"], dict):
            raise Failure("runtime inspect receipt is invalid: %s" % reply)
        if not isinstance(reply["pid"], int):
            raise Failure("runtime inspect pid is invalid: %s" % reply)
        return reply

    def controller_boot_id(self):
        return self.read_file("/proc/sys/kernel/random/boot_id").strip()

    def status(self):
        reply = self.cli_json(["status", "notes", "--host", self.cfg["observer_alias"]])
        staged = [env for env in reply["status"]["environments"] if env["env"] == STAGING]
        if len(staged) != 1:
            raise Failure("status has no single staging environment: %s" % reply["status"])
        return reply, staged[0]

    def wait_build(self, commit, expect=0):
        return self.cli_json(
            ["wait", "build", "notes", "--commit", commit, "--host", self.cfg["observer_alias"],
             "--timeout", "25m"],
            expect=expect, timeout=self.cfg["build_timeout_seconds"] + 120)

    def wait_ready(self, commit):
        return self.cli_json(
            ["wait", "ready", "notes", "--commit", commit, "--env", STAGING,
             "--host", self.cfg["observer_alias"], "--timeout", "10m"],
            timeout=self.cfg["ready_timeout_seconds"] + 120)

    def artifacts(self):
        code, output = self.run("ls -1A %s 2>/dev/null || true" % self.clean(self.cfg["artifacts"]), 60)
        if code != 0:
            raise Failure("cannot list published artifacts:\n%s" % output)
        return sorted(line for line in output.splitlines() if line.strip())

    def assert_no_artifact(self, commit):
        code, output = self.run("grep -rlF %s %s 2>/dev/null || true" % (
            self.clean(commit), self.clean(self.cfg["artifacts"])), 60)
        if code != 0:
            raise Failure("cannot search published artifacts:\n%s" % output)
        if output.strip():
            raise Failure("a failed build published an artifact for %s:\n%s" % (commit, output.strip()))

    def version(self, host=None):
        return self.app_request("/version", host=host, auth=False)

    def notes(self, method="GET", auth=True):
        return self.app_request("/notes", method=method, auth=auth)

    def app_version(self, expected):
        status, body = self.version()
        if status != "200":
            raise Failure("private /version returned %s: %s" % (status, body))
        try:
            value = json.loads(body)["commit"]
        except (ValueError, KeyError):
            raise Failure("invalid /version body: %r" % body)
        if value != expected:
            raise Failure("/version is %s, wanted %s" % (value, expected))
        return value

    def app_notes(self, expected):
        status, body = self.notes()
        if status != "200":
            raise Failure("/notes returned %s: %s" % (status, body))
        try:
            value = json.loads(body)
        except ValueError:
            raise Failure("invalid /notes body: %r" % body)
        if value is None:
            # The app encodes an uninitialized slice as JSON null.
            value = []
        if value != expected:
            raise Failure("/notes is %r, wanted %r" % (value, expected))
        return value

    def write_note(self):
        status, body = self.notes(method="POST")
        if status != "201":
            raise Failure("fixture note write returned %s: %s" % (status, body))

    def assert_receipt(self, receipt, commit, generation, digest, phase="active"):
        value = receipt_fields(receipt)
        if value["phase"] != phase or value["commit"] != commit or value["generation"] != generation:
            raise Failure("receipt is %s, wanted commit %s generation %d phase %s" % (
                value, commit, generation, phase))
        if value["app"] != "notes" or value["env"] != STAGING or not value["operation_id"]:
            raise Failure("receipt identity is invalid: %s" % value)
        if not DIGEST.match(value["digest"] or "") or (digest is not None and value["digest"] != digest):
            raise Failure("receipt digest is invalid: %s" % value)
        return value

    def wait_for(self, predicate, seconds, label):
        deadline = time.time() + seconds
        while time.time() < deadline:
            if predicate():
                return
            time.sleep(0.5)
        raise Failure("timed out waiting for " + label)

    def wait_sockets(self):
        self.wait_for(lambda: self.run(
            "test -S %s/admin.sock && test -S %s/observer.sock" % (
                self.cfg["state_dir"], self.cfg["state_dir"]), 60)[0] == 0,
            90, "the private control sockets")

    def wait_version(self, commit):
        def live():
            status, body = self.version()
            if status != "200":
                return False
            try:
                return json.loads(body).get("commit") == commit
            except ValueError:
                return False
        self.wait_for(live, 120, "private /version " + commit)

    def start_controller(self):
        # The runtime supervisor may legitimately refuse to start with a
        # damaged volume; the controller must still come up to report a block.
        self.sh("systemctl start %s || true" % self.cfg["runtime_unit"], timeout=180)
        self.sh("systemctl start %s" % self.cfg["controller_unit"], timeout=180)
        self.sh("systemctl is-active --quiet %s" % self.cfg["controller_unit"], timeout=120)
        self.wait_sockets()

    def wait_services(self):
        self.start_controller()
        self.sh("systemctl is-active --quiet %s" % self.cfg["runtime_unit"], timeout=180)

    def stop_services(self):
        self.sh("systemctl stop %s %s" % (self.cfg["controller_unit"], self.cfg["runtime_unit"]), timeout=180)
        self.wait_for(lambda: not self.qemu_pids(self.cfg["runtime_unit"]), 60,
                      "the runtime guest to be reaped")
        self.assert_no_runtime()

    def daemon_pid(self):
        return int(self.sh("systemctl show -p MainPID --value %s" % self.cfg["controller_unit"]).strip())

    def assert_requests_allowed(self):
        allowed = re.compile(
            r"^(api\.github\.com (POST /app/installations/3/access_tokens jwt 201"
            r"|GET /repos/fixture/notes token 200"
            r"|GET /repos/fixture/notes/branches/main token 200"
            r"|GET /repos/fixture/notes/tarball/[0-9a-f]{40} token 302)"
            r"|codeload\.github\.com GET /fixture/notes/tar\.gz/[0-9a-f]{40} none 200)$")
        for line in self.requests():
            if not allowed.match(line):
                raise Failure("unexpected GitHub fixture request: %r" % line)

    def count_request(self, line):
        return sum(1 for value in self.requests() if value == line)

    def assert_transfer_once(self, commit):
        api_line = "api.github.com GET /repos/fixture/notes/tarball/%s token 302" % commit
        archive_line = "codeload.github.com GET /fixture/notes/tar.gz/%s none 200" % commit
        if self.count_request(api_line) != 1 or self.count_request(archive_line) != 1:
            raise Failure("expected exactly one source transfer for %s" % commit)

    def volume_hash(self):
        return self.sh("sha256sum %s" % self.clean(self.cfg["volume_path"])).split()[0]

    def state_path(self):
        return self.cfg["state_dir"] + "/runtime/guest-state.json"

    def state_hash(self):
        return self.sh("sha256sum %s" % self.clean(self.state_path())).split()[0]

    def scratch_path(self, name):
        return self.scratch + "/" + name

    # -- phases ------------------------------------------------------------

    def preconditions(self):
        # Read the disposable marker before anything is started or changed.
        if "disposable" not in self.read_file("/etc/yesi-installed-fixture.disposable"):
            raise Failure("this is not a marked disposable fixture")
        self.sh("test -c /dev/kvm", label="native KVM is required for both guests")
        self.load_commits()
        scratch = self.sh("mktemp -d /var/lib/yesi-installed-acceptance.XXXXXXXX").strip()
        if not SCRATCH.match(scratch):
            raise Failure("unexpected acceptance scratch path %r" % scratch)
        self.sh("chmod 0700 %s" % self.clean(scratch))
        self.scratch = scratch
        self.wait_services()
        exe = self.sh("readlink -f /proc/%d/exe" % self.daemon_pid()).strip()
        if exe != self.cfg["daemon_exe"]:
            raise Failure("serving daemon is %s, not the packaged yesid %s" % (exe, self.cfg["daemon_exe"]))
        if self.requests():
            raise Failure("the GitHub fixture was contacted before enrollment: %s" % self.requests())
        status, body = self.version()
        if status != "503":
            raise Failure("private /version is %s before any activation: %s" % (status, body))
        status, _ = self.app_request("/version", host="wrong.example.test", auth=False)
        if status != "404":
            raise Failure("app listener accepted a wrong Host with %s" % status)
        status, _ = self.app_request("/version", host=self.cfg["hook_host"], auth=False)
        if status != "404":
            raise Failure("app listener proxied the webhook host with %s" % status)
        self.deliver("installed-bad-signature", self.c, expect=401, bad_signature=True)
        self.deliver("installed-wrong-host", self.c, expect=404, host="wrong.example.test")
        self.deliver("installed-wrong-path", self.c, expect=404, path="/not-the-webhook")
        if self.requests():
            raise Failure("a rejected delivery reached GitHub: %s" % self.requests())
        self.operator("ssh-keyscan -t ed25519 127.0.0.1 > %s/.ssh/known_hosts" %
                      self.clean(self.cfg["operator_home"]), label="record the fixture sshd host key")
        self.sh("chown %s:\"$(id -gn %s)\" %s/.ssh/known_hosts && chmod 0600 %s/.ssh/known_hosts" % (
            self.cfg["operator"], self.cfg["operator"], self.clean(self.cfg["operator_home"]),
            self.clean(self.cfg["operator_home"])))
        self.log("preconditions", "KVM present, packaged daemon %s, scratch %s" % (exe, scratch))

    def enrollment(self):
        before = self.requests()
        reply = self.cli_json(["enroll", "--host", self.cfg["admin_alias"]])
        if not reply.get("ok") or not reply.get("app"):
            raise Failure("admin enrollment was refused: %s" % reply)
        if reply["app"]["slug"] != "notes" or reply["app"]["repository"]["id"] != self.cfg["repository"]["id"]:
            raise Failure("enrollment returned the wrong app: %s" % reply["app"])
        expected = [
            "api.github.com POST /app/installations/3/access_tokens jwt 201",
            "api.github.com GET /repos/fixture/notes token 200",
            "api.github.com POST /app/installations/3/access_tokens jwt 201",
        ]
        if self.requests() != before + expected:
            raise Failure("enrollment issued unexpected GitHub requests: %s" % self.requests())
        self.requests_enroll = len(self.requests())
        refused = self.cli_json(["enroll", "--host", self.cfg["admin_alias"], "--build-now"], expect=4)
        if refused.get("ok") or refused.get("problem", {}).get("reason") != "ineligible":
            raise Failure("staging accepted enroll --build-now: %s" % refused)
        denied = self.cli_json(["enroll", "--host", self.cfg["observer_alias"]], expect=3)
        if denied.get("ok") or denied.get("problem", {}).get("reason") != "unauthorized":
            raise Failure("observer could enroll: %s" % denied)
        if len(self.requests()) != self.requests_enroll:
            raise Failure("refused enrollment contacted GitHub: %s" % self.requests())
        reply, staged = self.status()
        if not reply.get("ok") or staged.get("current"):
            raise Failure("enrollment alone reported a running staging app: %s" % reply["status"])
        self.sh("test -z \"$(ls -1A %s)\"" % self.clean(self.cfg["artifacts"]),
                label="enrollment alone published no artifact")
        if self.inspect(allow_absent=True) is not None:
            raise Failure("enrollment alone booted the runtime guest")
        self.assert_no_runtime()
        self.log("enrollment", "verified repo, refused build-now and observer enroll, no build, no guest")

    def deploy(self, name, commit, generation):
        self.set_head(commit)
        self.deliver("installed-" + name, commit)
        built = self.wait_build(commit)
        if not built.get("ok") or not built.get("artifact"):
            raise Failure("%s wait_build failed: %s" % (name, built))
        artifact = built["artifact"]
        if artifact["class"] != "linux_guest" or not artifact["tests_passed"]:
            raise Failure("%s artifact is not a tested linux_guest: %s" % (name, artifact))
        if artifact["commit"] != commit or artifact["repo_id"] != self.cfg["repository"]["id"]:
            raise Failure("%s artifact identity is wrong: %s" % (name, artifact))
        if artifact["target_system"] != self.cfg["target_system"]:
            raise Failure("%s artifact target is wrong: %s" % (name, artifact))
        if not DIGEST.match(artifact["digest"]) or not artifact["entrypoint"].startswith("bin/"):
            raise Failure("%s artifact digest or entrypoint is invalid: %s" % (name, artifact))
        self.assert_builder_gone()
        self.assert_transfer_once(commit)
        ready = self.wait_ready(commit)
        if not ready.get("ok") or not ready.get("ready"):
            raise Failure("%s wait_ready failed: %s" % (name, ready))
        receipt = self.assert_receipt(ready["ready"], commit, generation, artifact["digest"])
        if ready["ready"].get("ready") is not True:
            raise Failure("%s receipt is not ready: %s" % (name, ready))
        observed = self.inspect()
        if receipt_fields(observed["receipt"]) != receipt or observed["ready"] is not True or observed["pid"] <= 0:
            raise Failure("%s live runtime does not match the receipt: %s" % (name, observed))
        self.assert_single_runtime()
        self.app_version(commit)
        return receipt, observed

    def phase_a(self):
        receipt, observed = self.deploy("a", self.a, 1)
        self.receipt_a, self.inspect_a = receipt, observed
        if observed["boot_id"] == self.controller_boot_id():
            raise Failure("the runtime guest reports the controller boot id")
        if self.qemu_pids(self.cfg["controller_unit"]):
            raise Failure("the controller cgroup still runs a builder guest")
        status, body = self.notes(auth=False)
        if status != "401":
            raise Failure("unauthenticated /notes returned %s: %s" % (status, body))
        status, body = self.app_request("/nope", auth=False)
        if status != "404":
            raise Failure("an unsupported app path returned %s: %s" % (status, body))
        self.app_notes([])
        self.write_note()
        self.app_notes(["local recovery note"])
        self.log("A", "generation 1 active, /version=%s, one note written, boot=%s" % (
            self.a, observed["boot_id"]))

    def phase_b(self):
        before = len(self.requests())
        receipt, observed = self.deploy("b", self.b, 2)
        if receipt["digest"] == self.receipt_a["digest"]:
            raise Failure("B reused A's artifact digest")
        if receipt["operation_id"] == self.receipt_a["operation_id"]:
            raise Failure("B reused A's operation id")
        if observed["boot_id"] != self.inspect_a["boot_id"]:
            raise Failure("the warm switch replaced the runtime boot: %s -> %s" % (
                self.inspect_a["boot_id"], observed["boot_id"]))
        if observed["pid"] == self.inspect_a["pid"]:
            raise Failure("the warm switch kept the previous writer process")
        if len(self.requests()) <= before:
            raise Failure("B did not transfer its own source")
        notes = self.app_notes(["local recovery note migrated"])
        if sum(note.count(" migrated") for note in notes) != 1:
            raise Failure("the migration ran more than once: %s" % notes)
        self.receipt_b, self.inspect_b = receipt, observed
        self.log("B", "generation 2, same boot, new writer %d, one migrated note" % observed["pid"])

    def phase_duplicate_b(self):
        before_requests = list(self.requests())
        before_artifacts = self.artifacts()
        self.deliver("installed-b", self.b)  # same delivery id as the accepted B push
        time.sleep(2)
        reply, staged = self.status()
        if not staged.get("current"):
            raise Failure("duplicate B left no active staging receipt: %s" % reply["status"])
        self.assert_receipt(staged["current"], self.b, 2, self.receipt_b["digest"])
        observed = self.inspect()
        if receipt_fields(observed["receipt"]) != self.receipt_b or observed["boot_id"] != self.inspect_b["boot_id"]:
            raise Failure("duplicate B changed the serving guest: %s" % observed)
        if observed["pid"] != self.inspect_b["pid"]:
            raise Failure("duplicate B restarted the writer")
        if self.requests() != before_requests:
            raise Failure("duplicate B contacted GitHub: %s" % self.requests()[len(before_requests):])
        if self.artifacts() != before_artifacts:
            raise Failure("duplicate B published an artifact")
        self.app_version(self.b)
        self.app_notes(["local recovery note migrated"])
        self.log("duplicate B", "same delivery id: unchanged generation, writer, artifact and requests")

    def phase_c(self):
        self.set_head(self.c)
        self.deliver("installed-c", self.c)
        # A failed build is a terminal operation failure: exit 4, build_failed.
        failed = self.wait_build(self.c, expect=4)
        if failed.get("ok") or failed.get("artifact"):
            raise Failure("C wait_build did not fail: %s" % failed)
        if failed.get("problem", {}).get("reason") != "build_failed":
            raise Failure("C did not report build_failed: %s" % failed)
        self.assert_no_artifact(self.c)
        self.assert_builder_gone()
        self.assert_transfer_once(self.c)
        observed = self.inspect()
        if receipt_fields(observed["receipt"]) != self.receipt_b or observed["boot_id"] != self.inspect_b["boot_id"]:
            raise Failure("failed C changed the serving guest: %s" % observed)
        self.assert_single_runtime()
        self.app_version(self.b)
        self.app_notes(["local recovery note migrated"])
        logs = self.cli_json(["logs", "notes", "--env", STAGING, "--host", self.cfg["observer_alias"]])
        if not logs.get("ok"):
            raise Failure("observer logs failed: %s" % logs)
        self.log("C", "build_failed with no published artifact; B unchanged at generation 2")

    def phase_restart(self):
        before_pid = self.daemon_pid()
        before_requests = list(self.requests())
        before_artifacts = self.artifacts()
        self.sh("systemctl restart %s" % self.cfg["controller_unit"], timeout=180)
        self.sh("systemctl is-active --quiet %s" % self.cfg["controller_unit"], timeout=120)
        self.wait_sockets()
        self.wait_version(self.b)
        after_pid = self.daemon_pid()
        if after_pid == before_pid or after_pid <= 0:
            raise Failure("the controller PID did not change across a restart: %d" % after_pid)
        exe = self.sh("readlink -f /proc/%d/exe" % after_pid).strip()
        if exe != self.cfg["daemon_exe"]:
            raise Failure("the restarted controller is %s" % exe)
        reply, staged = self.status()
        if not staged.get("current"):
            raise Failure("the restarted controller did not reconcile B: %s" % reply["status"])
        self.assert_receipt(staged["current"], self.b, 2, self.receipt_b["digest"])
        observed = self.inspect()
        if receipt_fields(observed["receipt"]) != self.receipt_b or observed["boot_id"] != self.inspect_b["boot_id"]:
            raise Failure("the controller restart changed the guest: %s" % observed)
        if observed["pid"] != self.inspect_b["pid"]:
            raise Failure("the controller restart restarted the writer")
        if self.requests() != before_requests or self.artifacts() != before_artifacts:
            raise Failure("the controller restart built or published an artifact")
        self.assert_single_runtime()
        self.app_version(self.b)
        self.app_notes(["local recovery note migrated"])
        self.log("restart", "controller PID %d -> %d, same boot, writer and receipt" % (before_pid, after_pid))

    def phase_daemon_unavailable(self):
        self.sh("systemctl stop %s" % self.cfg["controller_unit"], timeout=120)
        status, _ = self.app_request("/version", auth=False)
        if status != "000":
            raise Failure("the app route answered %s with the controller stopped" % status)
        denied = self.cli_json(["status", "notes", "--host", self.cfg["observer_alias"]], expect=6)
        if denied.get("problem", {}).get("reason") != "transport_error":
            raise Failure("a stopped daemon was not a transport failure: %s" % denied)
        self.sh("systemctl start %s" % self.cfg["controller_unit"], timeout=120)
        self.sh("systemctl is-active --quiet %s" % self.cfg["controller_unit"], timeout=120)
        self.wait_sockets()
        self.wait_version(self.b)
        self.log("daemon down", "no app route and a transport failure, not an app failure")

    def phase_planned_stop(self):
        before_requests = list(self.requests())
        self.sh("%s runtime-stop --state-dir %s" % (
            self.clean(self.cfg["yesid"]), self.clean(self.cfg["state_dir"])), timeout=300)
        status, body = self.version()
        if status != "503":
            raise Failure("planned stop left the route open: %s %s" % (status, body))
        self.assert_no_runtime()
        if self.requests() != before_requests:
            raise Failure("planned stop contacted GitHub: %s" % self.requests()[len(before_requests):])
        state = json.loads(self.read_file(self.state_path()))
        if state.get("intent") or not state.get("stopped"):
            raise Failure("planned stop did not persist a completed stop: %s" % state)
        self.assert_receipt(state["receipt"], self.b, 2, self.receipt_b["digest"])
        self.log("planned stop", "route 503, both guests reaped, exact B retained")

    def checkpoint_stopped(self):
        # Private copy on the same filesystem as the authorized volume; later
        # cases restore these exact bytes into the existing volume inode.
        self.sh("cp %s %s" % (self.clean(self.cfg["volume_path"]), self.clean(self.scratch_path("volume.stopped"))))
        self.sh("cp %s %s" % (self.clean(self.state_path()), self.clean(self.scratch_path("guest-state.stopped"))))
        self.sh("chmod 0600 %s %s" % (
            self.clean(self.scratch_path("volume.stopped")), self.clean(self.scratch_path("guest-state.stopped"))))
        self.stopped_volume_hash = self.sh(
            "sha256sum %s" % self.clean(self.scratch_path("volume.stopped"))).split()[0]
        self.stopped_state_hash = self.sh(
            "sha256sum %s" % self.clean(self.scratch_path("guest-state.stopped"))).split()[0]
        self.log("checkpoint", "stopped volume and controller state retained privately")

    def restore_stopped(self):
        # Same inode for the authorized volume: the runtime pins device and
        # inode, so content is copied into the existing file, never replaced.
        self.stop_services()
        self.sh("test -e %s" % self.clean(self.cfg["volume_path"]),
                label="the authorized volume must still exist")
        self.sh("cat %s > %s" % (
            self.clean(self.scratch_path("volume.stopped")), self.clean(self.cfg["volume_path"])))
        self.sh("chown %s:%s %s && chmod 0600 %s" % (
            self.cfg["service_user"], self.cfg["service_user"],
            self.clean(self.cfg["volume_path"]), self.clean(self.cfg["volume_path"])))
        self.sh("cat %s > %s" % (
            self.clean(self.scratch_path("guest-state.stopped")), self.clean(self.state_path())))
        self.sh("chown %s:%s %s && chmod 0600 %s" % (
            self.cfg["service_user"], self.cfg["service_user"],
            self.clean(self.state_path()), self.clean(self.state_path())))
        if self.sh("sha256sum %s" % self.clean(self.cfg["volume_path"])).split()[0] != self.stopped_volume_hash:
            raise Failure("the retained volume was not restored to the stopped checkpoint")
        if self.state_hash() != self.stopped_state_hash:
            raise Failure("the controller state was not restored to the stopped checkpoint")
        self.log("restore", "stopped checkpoint restored onto the authorized inode")

    def dump_image(self, image):
        target = self.scratch_path("dump")
        self.sh("rm -rf %s && install -d -m 0700 %s" % (self.clean(target), self.clean(target)))
        self.sh("%s -R %s %s > /dev/null 2>&1" % (
            self.clean(self.cfg["debugfs"]), shlex.quote("rdump / " + target), self.clean(image)),
            timeout=300)
        return target

    def phase_offline_disk(self):
        # Validate the retained bytes, never a mounted filesystem or its counters.
        dump = self.dump_image(self.scratch_path("volume.stopped"))
        receipt = json.loads(self.sh("cat %s" % self.clean(dump + "/receipt.json")))
        self.assert_receipt(receipt, self.b, 2, self.receipt_b["digest"])
        self.sh("install -d -m 0700 %s/db" % self.clean(dump))
        self.sh("cp %s/data/notes.db* %s/db/ 2>/dev/null || cp %s/data/notes.db %s/db/" % (
            self.clean(dump), self.clean(dump), self.clean(dump), self.clean(dump)), timeout=120)
        count = self.sh("%s %s/db/notes.db \"SELECT count(*) FROM schema_migrations WHERE name = '002.sql';\"" % (
            self.clean(self.cfg["sqlite"]), self.clean(dump))).strip()
        if count != "1":
            raise Failure("'002.sql' is recorded %s times on the stopped volume" % count)
        rows = self.sh("%s %s/db/notes.db \"SELECT count(*) FROM notes;\"" % (
            self.clean(self.cfg["sqlite"]), self.clean(dump))).strip()
        if rows != "1":
            raise Failure("the stopped volume holds %s note rows" % rows)
        body = self.sh("%s %s/db/notes.db \"SELECT body FROM notes ORDER BY id;\"" % (
            self.clean(self.cfg["sqlite"]), self.clean(dump))).strip()
        if body != "local recovery note migrated":
            raise Failure("the stopped volume holds %r instead of one migrated note" % body)
        self.log("offline disk", "checkpoint receipt is exact B; one note; '002.sql' recorded once")

    def reattach(self, expect=0):
        code, output = self.run("%s runtime-reattach --state-dir %s" % (
            self.clean(self.cfg["yesid"]), self.clean(self.cfg["state_dir"])), 900)
        failed = (code == 0) if expect is None else (code != expect)
        if failed:
            wanted = "a nonzero exit" if expect is None else str(expect)
            raise Failure("runtime-reattach: exit %d, wanted %s\n%s" % (code, wanted, output.strip()))
        return output

    def refuse(self, label):
        # The maintenance CLI may report only a generic blocked message; the
        # invariants below are what the controller must actually guarantee.
        output = self.reattach(expect=None)
        if not output.strip():
            raise Failure("%s: runtime-reattach refused without any message" % label)
        status, body = self.version()
        if status != "503":
            raise Failure("%s: a blocked recovery case opened the route: %s %s" % (label, status, body))
        reply, staged = self.status()
        if not reply.get("ok") or staged.get("current"):
            raise Failure("%s: a block was reported as an app failure: %s" % (label, reply["status"]))
        self.log("refused: " + label, output.strip().splitlines()[0][:200])

    def approve(self, label):
        before_requests = list(self.requests())
        self.wait_services()
        self.reattach()
        observed = self.inspect()
        if receipt_fields(observed["receipt"]) != self.receipt_b:
            raise Failure("%s: the replacement boot changed the receipt: %s" % (label, observed))
        if observed["boot_id"] == self.inspect_b["boot_id"]:
            raise Failure("%s: the replacement boot reused the previous boot id" % label)
        if observed["volume_id"] != self.cfg["volume_id"] or observed["pid"] <= 0 or observed["ready"] is not True:
            raise Failure("%s: the replacement boot is not ready on the authorized volume: %s" % (
                label, observed))
        self.assert_single_runtime()
        self.app_version(self.b)
        notes = self.app_notes(["local recovery note migrated"])
        if sum(note.count(" migrated") for note in notes) != 1:
            raise Failure("%s: the reattached disk shows a repeated migration: %s" % (label, notes))
        if self.requests() != before_requests:
            raise Failure("%s: reattach contacted GitHub: %s" % (label, self.requests()[len(before_requests):]))
        self.log("reattach: " + label, "new boot %s, same volume, exact B generation 2" % observed["boot_id"])
        return observed

    def negative_missing_disk(self):
        self.restore_stopped()
        absent = self.scratch_path("volume.absent")
        self.sh("mv %s %s" % (self.clean(self.cfg["volume_path"]), self.clean(absent)))
        self.start_controller()
        self.refuse("missing disk")
        self.assert_no_runtime()
        self.sh("test ! -e %s" % self.clean(self.cfg["volume_path"]),
                label="a missing volume was not initialized")
        self.sh("mv %s %s" % (self.clean(absent), self.clean(self.cfg["volume_path"])))
        self.stop_services()
        self.log("blocked: missing disk", "refused, no guest booted, volume not created")

    def negative_conflicting_receipt(self):
        self.restore_stopped()
        image = self.scratch_path("conflict.ext4")
        self.sh("cp %s %s" % (self.clean(self.scratch_path("volume.stopped")), self.clean(image)))
        extracted = self.scratch_path("receipt.json")
        self.sh("%s -R %s %s > /dev/null 2>&1" % (
            self.clean(self.cfg["debugfs"]), shlex.quote("dump /receipt.json " + extracted),
            self.clean(image)))
        receipt = json.loads(self.read_file(extracted))
        if not receipt.get("operation_id"):
            raise Failure("the retained receipt has no operation id")
        receipt["operation_id"] = "conflicting-fixture-operation"
        self.write_file(self.scratch_path("receipt-conflict.json"), json.dumps(receipt))
        self.sh("%s -w -R %s %s > /dev/null 2>&1" % (
            self.clean(self.cfg["debugfs"]), shlex.quote("rm /receipt.json"), self.clean(image)))
        self.sh("%s -w -R %s %s > /dev/null 2>&1" % (
            self.clean(self.cfg["debugfs"]),
            shlex.quote("write %s /receipt.json" % self.scratch_path("receipt-conflict.json")),
            self.clean(image)))
        def payload_hashes(volume):
            # ext4 mount counters may legitimately change. Compare every regular
            # file in the stopped image, including receipt, WAL and rollback journal.
            dumped = self.dump_image(volume)
            return self.sh("cd %s && find . -type f -print0 | sort -z | xargs -0 -r sha256sum" %
                           self.clean(dumped))

        before = payload_hashes(image)
        if json.loads(self.read_file(self.scratch_path("dump/receipt.json"))) != receipt:
            raise Failure("the offline conflict fixture was not written")
        # Copy the modified bytes into the existing authorized volume inode.
        self.sh("cat %s > %s" % (self.clean(image), self.clean(self.cfg["volume_path"])))
        self.sh("chown %s:%s %s && chmod 0600 %s" % (
            self.cfg["service_user"], self.cfg["service_user"],
            self.clean(self.cfg["volume_path"]), self.clean(self.cfg["volume_path"])))
        self.start_controller()
        self.refuse("conflicting receipt")
        # The supervisor discards a guest that reports a conflicting receipt
        # during boot. Do not stop it on behalf of the implementation.
        self.assert_no_runtime()
        if before != payload_hashes(self.cfg["volume_path"]):
            raise Failure("the conflicting receipt or retained data changed")
        self.log("blocked: conflicting receipt", "route 503, guest reaped; all retained file hashes unchanged")

    def negative_unfinished_operation(self):
        self.restore_stopped()
        state = json.loads(self.read_file(self.state_path()))
        # Valid durable state with an unfinished action and no completed stop.
        state.pop("stopped", None)
        state["intent"] = {"action": "confirm", "receipt": state["receipt"]}
        self.write_file(self.state_path(), json.dumps(state))
        self.sh("chown %s:%s %s && chmod 0600 %s" % (
            self.cfg["service_user"], self.cfg["service_user"],
            self.clean(self.state_path()), self.clean(self.state_path())))
        crafted = self.state_hash()
        self.start_controller()
        self.refuse("unfinished operation")
        self.assert_no_runtime()
        if self.state_hash() != crafted:
            raise Failure("an unfinished operation was resolved or rewritten")
        self.stop_services()
        self.log("blocked: unfinished operation", "refused without a boot; state unchanged")

    def cleanup(self):
        if self.scratch:
            self.sh("rm -rf %s" % self.clean(self.scratch), label="remove the acceptance scratch")
            self.scratch = None

    def finish(self):
        self.assert_requests_allowed()
        self.assert_builder_gone()
        self.assert_single_runtime()
        self.assert_no_artifact(self.c)
        reply, staged = self.status()
        if not staged.get("current"):
            raise Failure("the final observer read lost the active receipt")
        self.assert_receipt(staged["current"], self.b, 2, self.receipt_b["digest"])
        self.log("summary", "%s acceptance passed in %.0fs: A=%s B=%s C=%s" % (
            self.mode, time.time() - self.started, self.a, self.b, self.c))
        self.cleanup()

    def log(self, step, message):
        print("INSTALLED %-24s %s" % (step + ":", message), flush=True)

    def execute(self):
        self.preconditions()
        self.enrollment()
        self.phase_a()
        if self.mode == "quick":
            self.assert_requests_allowed()
            self.log("summary", "quick acceptance passed in %.0fs: A=%s" % (time.time() - self.started, self.a))
            self.cleanup()
            return
        self.phase_b()
        self.phase_duplicate_b()
        self.phase_c()
        self.phase_restart()
        self.phase_daemon_unavailable()
        self.phase_planned_stop()
        self.checkpoint_stopped()
        self.phase_offline_disk()
        # Prove the replacement boot first, then isolate each refusal from the
        # same stopped checkpoint so no case inherits another's side effects.
        self.approve("planned stop")
        self.negative_missing_disk()
        self.negative_conflicting_receipt()
        self.negative_unfinished_operation()
        self.restore_stopped()
        self.approve("after blocked cases")
        self.finish()


def accept(run, cfg, mode="full"):
    """Run the acceptance sequence through `run(command, timeout) -> (code, output)`."""
    if mode not in ("quick", "full"):
        raise ValueError("mode must be quick or full")
    Installed(run, cfg, mode).execute()


def run_node(machine, mode):
    """Wait for the fixture node and run the acceptance through `machine.execute`."""
    def run(command, timeout):
        return machine.execute(command, timeout=timeout)

    machine.start()
    machine.wait_for_unit("multi-user.target")
    machine.wait_for_unit("yesi-fixture-setup.service")
    machine.wait_for_unit("yesi-fixture-github.service")
    machine.wait_for_open_port(443)
    machine.wait_until_succeeds("test -r /run/yesi-fixture/acceptance-config.json")
    cfg = json.loads(machine.succeed("cat /run/yesi-fixture/acceptance-config.json"))
    accept(run, cfg, mode)


def local_run(command, timeout):
    try:
        result = subprocess.run(["/bin/sh", "-c", command], capture_output=True, text=True,
                                timeout=timeout)
    except subprocess.TimeoutExpired:
        return 1, "command timed out after %ss: %s" % (timeout, command)
    return result.returncode, result.stdout + result.stderr


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--local", action="store_true", required=True)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--quick", action="store_true")
    group.add_argument("--full", action="store_true")
    parser.add_argument("--config", default="/run/yesi-fixture/acceptance-config.json")
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise SystemExit("the acceptance assertions inspect a private service and require root")
    with open(args.config) as f:
        cfg = json.load(f)
    accept(local_run, cfg, "quick" if args.quick else "full")


if __name__ == "__main__":
    main()
