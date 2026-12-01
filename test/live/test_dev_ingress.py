"""Offline checks of the committed cloudflared ingress fragment; no cloud calls."""
import http.client
import re
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

TEMPLATE = Path(__file__).resolve().parents[2] / "infra/cloudflare/dev-ingress.yml"


def read_rules():
    # Deliberately accept only the small YAML subset used by this template, so
    # an unsupported edit fails closed rather than being silently ignored.
    rules = []
    for raw in TEMPLATE.read_text().splitlines():
        if not raw.strip() or raw.lstrip().startswith("#") or raw == "ingress:":
            continue
        match = re.fullmatch(r"(?:  (- )|    ())(hostname|path|service): (\S+)", raw)
        if not match:
            raise ValueError("unsupported ingress line: " + raw)
        first, _, key, value = match.groups()
        if first:
            rules.append({})
        if not rules or key in rules[-1]:
            raise ValueError("invalid or duplicate rule key")
        rules[-1][key] = value
    return rules


def select(rules, host, path):
    for rule in rules:
        if "hostname" in rule and rule["hostname"] != host:
            continue
        if "path" in rule and not re.search(rule["path"], path):
            continue
        return rule["service"]
    raise ValueError("missing catch-all")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(self.server.label.encode())

    def log_message(self, *args):
        pass


class IngressTest(unittest.TestCase):
    def test_exact_template_and_route_selection_with_fake_upstreams(self):
        rules = read_rules()
        self.assertEqual(rules, [
            {"hostname": "yesi-dev-hooks.0kv.in", "path": "^/github/webhook$", "service": "http://127.0.0.1:18080"},
            {"hostname": "yesi-dev-notes.0kv.in", "service": "http://127.0.0.1:18081"},
            {"service": "http_status:404"},
        ])
        servers = []
        try:
            for label in ("webhook", "app"):
                server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
                server.label = label
                threading.Thread(target=server.serve_forever, daemon=True).start()
                servers.append(server)
            upstreams = {rules[0]["service"]: servers[0], rules[1]["service"]: servers[1]}
            cases = [
                ("yesi-dev-hooks.0kv.in", "/github/webhook", "webhook"),
                ("yesi-dev-hooks.0kv.in", "/github/webhook/", None),
                ("yesi-dev-hooks.0kv.in", "/github/webhook/extra", None),
                ("yesi-dev-hooks.0kv.in", "/github/webhookx", None),
                ("yesi-dev-hooks.0kv.in", "/admin", None),
                ("yesi-dev-notes.0kv.in", "/", "app"),
                ("yesi-dev-notes.0kv.in", "/github/webhook", "app"),
                ("unknown.0kv.in", "/github/webhook", None),
                ("yesi-dev-hooks.0kv.in.attacker.example", "/github/webhook", None),
            ]
            for host, path, expected in cases:
                with self.subTest(host=host, path=path):
                    service = select(rules, host, path)
                    if expected is None:
                        self.assertEqual(service, "http_status:404")
                        continue
                    server = upstreams[service]
                    conn = http.client.HTTPConnection(*server.server_address, timeout=2)
                    try:
                        conn.request("GET", path, headers={"Host": host})
                        response = conn.getresponse()
                        self.assertEqual(response.status, 200)
                        self.assertEqual(response.read().decode(), expected)
                    finally:
                        conn.close()
        finally:
            for server in servers:
                server.shutdown()
                server.server_close()


if __name__ == "__main__":
    unittest.main()
