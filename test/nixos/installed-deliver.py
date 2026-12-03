#!/usr/bin/env python3
"""Deliver one signed synthetic GitHub push to the loopback receiver.

The installed daemon authenticates the delivery with the fixture webhook secret
and enqueues the event exactly as for a GitHub delivery. This helper signs the
exact body, sets the loopback Host header, and prints the HTTP status so the
acceptance script can assert accepted, rejected-signature, wrong-host and
wrong-path behavior without a live GitHub connection.
"""
import argparse
import hashlib
import hmac
import http.client
import json
import sys
from urllib.parse import urlsplit


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--secret", required=True)
    parser.add_argument("--delivery", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--url", default="http://127.0.0.1:18080/github/webhook")
    parser.add_argument("--host", default="hooks.example.test")
    parser.add_argument("--event", default="push")
    parser.add_argument("--repository-id", type=int, default=2)
    parser.add_argument("--installation-id", type=int, default=3)
    parser.add_argument("--ref", default="refs/heads/main")
    parser.add_argument("--expect", type=int, default=202)
    parser.add_argument("--bad-signature", action="store_true")
    args = parser.parse_args()

    with open(args.secret) as f:
        secret = f.read().strip()
    body = json.dumps({
        "ref": args.ref,
        "after": args.commit,
        "deleted": False,
        "repository": {"id": args.repository_id, "fork": False},
        "installation": {"id": args.installation_id},
    }, separators=(",", ":")).encode()
    signature = "sha256=" + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
    if args.bad_signature:
        signature = "sha256=" + "0" * 64
    url = urlsplit(args.url)
    if url.scheme != "http" or url.hostname != "127.0.0.1":
        raise SystemExit("fixture delivery requires an explicit loopback http URL")
    conn = http.client.HTTPConnection(url.hostname, url.port or 80, timeout=10)
    conn.request("POST", url.path, body=body, headers={
        "Host": args.host,
        "Content-Type": "application/json",
        "Content-Length": str(len(body)),
        "X-GitHub-Event": args.event,
        "X-GitHub-Delivery": args.delivery,
        "X-Hub-Signature-256": signature,
    })
    response = conn.getresponse()
    response.read()
    status = response.status
    conn.close()
    print("status=%d" % status)
    if status != args.expect:
        print("expected status %d, got %d" % (args.expect, status), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
