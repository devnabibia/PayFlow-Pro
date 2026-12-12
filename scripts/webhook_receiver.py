#!/usr/bin/env python3
"""Minimal merchant webhook receiver that verifies PayFlow signatures and dedupes events.

    python3 scripts/webhook_receiver.py whsec_xxx 9000
Then register http://host.docker.internal:9000 (or http://localhost:9000 outside Docker)
via POST /v1/webhook-endpoints.
"""
import hashlib, hmac, json, sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer

SECRET = sys.argv[1].encode()
PORT = int(sys.argv[2]) if len(sys.argv) > 2 else 9000
TOLERANCE = 300
seen = set()  # delivery is at-least-once: dedupe on event id (use a DB in real life)


class H(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        parts = dict(p.split("=", 1) for p in self.headers.get("X-PayFlow-Signature", "").split(","))
        ts, sig = parts.get("t", "0"), parts.get("v1", "")
        expected = hmac.new(SECRET, f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
        if not hmac.compare_digest(sig, expected) or abs(time.time() - int(ts)) > TOLERANCE:
            self.send_response(401); self.end_headers(); return
        event = json.loads(body)
        if event["id"] in seen:
            print("duplicate event, ignoring", event["id"])
        else:
            seen.add(event["id"])
            print(event["type"], json.dumps(event["data"]))
        self.send_response(200); self.end_headers()

    def log_message(self, *a):
        pass


HTTPServer(("0.0.0.0", PORT), H).serve_forever()
