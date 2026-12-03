#!/usr/bin/env python3
"""VM-local TLS GitHub App fixture for the installed acceptance check.

The installed daemon uses the normal provider (internal/source/github); it has
no API base-URL override. The check maps api.github.com and codeload.github.com
to 127.0.0.1 and gives yesi.service a fixture-only trust root, so every App
request arrives here. Only the endpoints the provider calls are answered, with
exactly the scheduled A/B/C commit as the protected head:

  POST /app/installations/<id>/access_tokens   installation token (App JWT)
  GET  /repos/<repo>                            repository metadata (token)
  GET  /repos/<repo>/branches/main              protected head (token)
  GET  /repos/<repo>/tarball/<sha>              302 to the archive (token)
  GET  /<repo>/tar.gz/<sha> (codeload)          exact git-archive bytes (no auth)

Every request is appended to <root>/requests as one line
"<host> <method> <path> <auth> <status>" so the check can prove the daemon
issued only the expected calls and nothing was rejected. The fixture never
contacts a real GitHub host and never mints a usable credential.
"""
import argparse
import datetime
import json
import os
import re
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOKEN = "fixture-installation-token"
MAX_BODY = 1 << 20
MAX_ARCHIVE = 64 << 20
COMMIT = re.compile(r"^[0-9a-f]{40}$")


class Reject(Exception):
    def __init__(self, status):
        super().__init__(status)
        self.status = status


class Fixture:
    def __init__(self, root, repo, repo_id, installation):
        self.root = root
        self.repo = repo
        self.repo_id = repo_id
        self.installation = installation
        self.lock = threading.Lock()

    def record(self, host, method, path, auth, status):
        line = "%s %s %s %s %d\n" % (host, method, path, auth, status)
        with self.lock:
            fd = os.open(os.path.join(self.root, "requests"), os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o644)
            try:
                os.write(fd, line.encode())
                os.fsync(fd)
            finally:
                os.close(fd)

    def head(self):
        with open(os.path.join(self.root, "head")) as f:
            sha = f.read().strip()
        if not COMMIT.match(sha):
            raise Reject(500)
        return sha

    def tarball(self, sha):
        if not COMMIT.match(sha):
            raise Reject(404)
        path = os.path.join(self.root, "tarballs", sha + ".tar.gz")
        try:
            with open(path, "rb") as f:
                data = f.read(MAX_ARCHIVE + 1)
        except FileNotFoundError:
            raise Reject(404)
        if not data or len(data) > MAX_ARCHIVE:
            raise Reject(500)
        return data


def auth_kind(headers):
    value = headers.get("Authorization")
    if value is None:
        return "none"
    if not value.startswith("Bearer "):
        return "other"
    token = value[len("Bearer "):]
    if token == TOKEN:
        return "token"
    # The App JWT is an RS256 three-part compact JWS. The fixture does not
    # verify the signature; it does require that a JWT, not a token, was sent.
    parts = token.split(".")
    if len(parts) == 3 and all(parts[:2]):
        return "jwt"
    return "other"


def token_response():
    expires = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(minutes=30)
    return json.dumps({
        "token": TOKEN,
        "expires_at": expires.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "permissions": {"contents": "read", "metadata": "read"},
    }).encode()


def valid_token_request(body, repo_id):
    try:
        v = json.loads(body)
    except ValueError:
        raise Reject(400)
    if not isinstance(v, dict) or v.get("permissions") != {"contents": "read", "metadata": "read"}:
        raise Reject(400)
    ids = v.get("repository_ids")
    if ids is not None and ids != [repo_id]:
        raise Reject(400)
    return True


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "yesi-installed-fixture"

    def log_message(self, fmt, *args):
        pass

    def do_GET(self):
        self.exchange("GET")

    def do_POST(self):
        self.exchange("POST")

    def exchange(self, method):
        host = self.headers.get("Host", "")
        auth = auth_kind(self.headers)
        body = b""
        try:
            status, payload, headers = self.route(method, host, auth)
        except Reject as reject:
            status, payload, headers = reject.status, b"", {}
        except OSError:
            status, payload, headers = 500, b"", {}
        self.fixture.record(host, method, self.path, auth, status)
        self.send_response(status)
        for name, value in headers.items():
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        if payload:
            self.wfile.write(payload)

    @property
    def fixture(self):
        return self.server.fixture

    def read_body(self):
        length = self.headers.get("Content-Length")
        if length is None or not length.isdigit() or int(length) > MAX_BODY:
            raise Reject(400)
        data = self.rfile.read(int(length))
        if len(data) != int(length):
            raise Reject(400)
        return data

    def route(self, method, host, auth):
        f = self.fixture
        path = self.path
        if "?" in path or not path.startswith("/") or ".." in path or path.startswith("//"):
            raise Reject(400)
        if host == "api.github.com":
            return self.api(method, path, auth)
        if host == "codeload.github.com":
            return self.archive(method, path, auth)
        raise Reject(421)

    def api(self, method, path, auth):
        f = self.fixture
        tokens = "/app/installations/%d/access_tokens" % f.installation
        if method == "POST" and path == tokens:
            if auth != "jwt":
                raise Reject(401)
            valid_token_request(self.read_body(), f.repo_id)
            return 201, token_response(), {"Content-Type": "application/json"}
        if method != "GET":
            raise Reject(405)
        if auth != "token":
            raise Reject(401)
        if path == "/repos/" + f.repo:
            return 200, json.dumps({
                "id": f.repo_id, "full_name": f.repo, "fork": False, "default_branch": "main",
            }).encode(), {"Content-Type": "application/json"}
        if path == "/repos/" + f.repo + "/branches/main":
            return 200, json.dumps({
                "name": "main", "protected": True, "commit": {"sha": f.head()},
            }).encode(), {"Content-Type": "application/json"}
        prefix = "/repos/" + f.repo + "/tarball/"
        if path.startswith(prefix):
            sha = path[len(prefix):]
            f.tarball(sha)  # reject an unknown commit before redirecting
            return 302, b"", {"Location": "https://codeload.github.com/%s/tar.gz/%s" % (f.repo, sha)}
        raise Reject(404)

    def archive(self, method, path, auth):
        f = self.fixture
        if method != "GET" or auth != "none":
            raise Reject(401)
        prefix = "/" + f.repo + "/tar.gz/"
        if not path.startswith(prefix):
            raise Reject(404)
        return 200, f.tarball(path[len(prefix):]), {"Content-Type": "application/gzip"}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--root", required=True)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--repo-id", type=int, required=True)
    parser.add_argument("--installation", type=int, required=True)
    parser.add_argument("--cert", required=True)
    parser.add_argument("--key", required=True)
    parser.add_argument("--port", type=int, default=443)
    args = parser.parse_args()

    server = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    server.daemon_threads = True
    server.fixture = Fixture(args.root, args.repo, args.repo_id, args.installation)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(args.cert, args.key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
