#!/usr/bin/env python3
"""Send one request to the private app route from inside the fixture VM.

The fixture app password is read from a root-only file and never appears in
argv, the environment or the test log. Callers assert the printed status.
"""
import argparse
import base64
import http.client
import sys
from urllib.parse import urlsplit

MAX_RESPONSE = 64 << 10


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--password-file")
    parser.add_argument("--anonymous", action="store_true")
    parser.add_argument("--host", required=True)
    parser.add_argument("--url", required=True)
    parser.add_argument("--method", default="GET")
    args = parser.parse_args()
    if args.anonymous == bool(args.password_file):
        raise SystemExit("choose exactly one of --anonymous or --password-file")
    url = urlsplit(args.url)
    if url.scheme != "http" or url.hostname != "127.0.0.1" or not url.port:
        raise SystemExit("the fixture app route is an explicit loopback address")
    headers = {"Host": args.host}
    if args.password_file:
        with open(args.password_file) as f:
            password = f.read().strip()
        if not password:
            raise SystemExit("the fixture app password is empty")
        token = base64.b64encode(("fixture:" + password).encode()).decode()
        headers["Authorization"] = "Basic " + token
    connection = http.client.HTTPConnection(url.hostname, url.port, timeout=20)
    try:
        connection.request(args.method, url.path, body=b"", headers=headers)
        response = connection.getresponse()
        body = response.read(MAX_RESPONSE + 1)
        status = response.status
    except OSError as err:
        print("app request failed: %s" % err, file=sys.stderr)
        return 1
    finally:
        connection.close()
    if len(body) > MAX_RESPONSE:
        raise SystemExit("app response is too large")
    sys.stdout.write(body.decode("utf-8", "replace"))
    if body and not body.endswith(b"\n"):
        sys.stdout.write("\n")
    sys.stdout.write("status=%d\n" % status)
    return 0


if __name__ == "__main__":
    sys.exit(main())
