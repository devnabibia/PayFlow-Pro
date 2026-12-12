#!/usr/bin/env python3
"""Fires N payments with stable Idempotency-Keys, retrying through outages. Used by chaos.sh.

    python3 scripts/chaos_burst.py <api-key> <n>
Exits 0 only if all N were accepted and map to N distinct payment ids."""
import json, random, sys, threading, time, urllib.request, urllib.error
BASE, KEY, N = "http://localhost:8080", sys.argv[1], int(sys.argv[2])
results, lock = {}, threading.Lock()
def one(i):
    dest = random.choice(["2547%08d" % random.randint(10000000, 99999999) if random.random() < .6 else "1234567%05d" % random.randint(10000, 99999)])
    prov = "mpesa" if dest.startswith("254") else "bank"
    body = json.dumps({"kind": "collection", "provider": prov, "amount": 100 * random.randint(10, 900),
                       "currency": "KES", "destination": dest, "reference": f"chaos-{i}"}).encode()
    attempts = 0; replays = 0; t0 = time.time()
    while time.time() - t0 < 90:
        attempts += 1
        req = urllib.request.Request(BASE + "/v1/payments", data=body, method="POST", headers={
            "Authorization": "Bearer " + KEY, "Idempotency-Key": f"chaos-{i}", "Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=5) as r:
                if r.headers.get("Idempotent-Replayed") == "true": replays = 1
                with lock: results[i] = (json.load(r)["id"], attempts, replays)
                return
        except Exception:
            time.sleep(0.3)
    with lock: results[i] = (None, attempts, 0)
ts = [threading.Thread(target=one, args=(i,)) for i in range(N)]
[t.start() for t in ts]; [t.join() for t in ts]
ok = [v for v in results.values() if v[0]]
ids = {v[0] for v in ok}
print(f"burst: {len(ok)}/{N} accepted, {len(ids)} distinct payment ids, {sum(1 for v in ok if v[1] > 1)} needed retries, {sum(v[2] for v in ok)} server-side replays")
sys.exit(0 if len(ok) == N and len(ids) == N else 1)
