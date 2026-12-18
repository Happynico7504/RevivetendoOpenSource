#!/usr/bin/env python3
"""Sign and send a restartd request for one service, without a full bridge restart.

Usage: restart_cli.py <service> [--rebuild]
"""
import hashlib
import hmac
import json
import os
import secrets
import sys
import time
import urllib.request

SECRET_PATH = os.path.join(os.path.dirname(__file__), "secret.key")
BACKEND = "http://127.0.0.1:9333"


def rd_call(secret: str, method: str, path: str, payload: dict | None) -> dict:
    body = "" if payload is None else json.dumps(payload, separators=(",", ":"))
    ts = str(int(time.time()))
    nonce = secrets.token_hex(12)
    body_hash = hashlib.sha256(body.encode()).hexdigest()
    msg = "\n".join(["v1", method, path, ts, nonce, body_hash])
    sig = hmac.new(secret.encode(), msg.encode(), hashlib.sha256).hexdigest()
    req = urllib.request.Request(
        BACKEND + path,
        data=body.encode() if method == "POST" else None,
        method=method,
        headers={
            "Content-Type": "application/json",
            "X-RD-Timestamp": ts,
            "X-RD-Nonce": nonce,
            "X-RD-Signature": sig,
        },
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        return json.loads(resp.read().decode())


def main():
    if len(sys.argv) < 2:
        print("usage: restart_cli.py <service> [--rebuild]", file=sys.stderr)
        sys.exit(1)
    service = sys.argv[1]
    rebuild = "--rebuild" in sys.argv[2:]
    secret = open(SECRET_PATH).read().strip()
    result = rd_call(secret, "POST", "/v1/restart", {"service": service, "rebuild": rebuild})
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
