#!/usr/bin/env bash
# Container-level test: runs the REAL docker-compose.yml and checks health-gated startup, non-root runtime,
# parallel idempotency over the network, Postgres restarted mid-flight, app SIGKILLed from outside
# (restart policy), and graceful SIGTERM shutdown. Needs docker + curl + python3. Uses PG_PORT=15432.
cd "$(dirname "$0")/.."
B=http://localhost:8080; A="Authorization: Bearer dev-admin-token"
js() { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }
say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok()  { printf '  PASS  %s\n' "$*"; }
bad() { printf '  FAIL  %s\n' "$*"; }
docker compose down -v >/dev/null 2>&1
PG_PORT=15432 docker compose up -d >/dev/null 2>&1
for i in $(seq 1 40); do curl -fsS $B/readyz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS $B/readyz | grep -q ready && ok "readyz after compose up (health-gated startup)" || bad readyz

say "container hygiene"
U=$(docker compose exec -T payflow id -u); [ "$U" = 10001 ] && ok "payflow runs as non-root uid $U" || bad "uid=$U"
docker image inspect payflow-payflow --format '{{.Size}}' | awk '{printf "  info  final image %.1f MB (multi-stage)\n",$1/1048576}'
docker compose exec -T payflow sh -c 'ls /usr/local/go /src 2>&1 | head -1' | grep -q "No such" && ok "no Go toolchain/source in runtime image" || bad "build stage leaked"

say "demo script against the containers"
BASE=$B timeout 90 ./scripts/demo.sh 2>&1 | grep -E "status:|^\{.*available|\"ok\"|Idempotent-Replayed|HTTP/" | head -12

say "idempotency through the real network path (20 parallel identical requests)"
KEY=$(curl -fsS -X POST $B/admin/merchants -H "$A" -d '{"id":"stack1","name":"Stack"}' | js 'd["api_key"]')
BODY='{"kind":"collection","provider":"mpesa","amount":100000,"currency":"KES","destination":"254712345555"}'
mkdir -p /tmp/par; rm -f /tmp/par/*; for i in $(seq 1 20); do curl -s -o /tmp/par/r$i -w '%{http_code}\n' -X POST $B/v1/payments -H "Authorization: Bearer $KEY" -H "Idempotency-Key: par-1" -d "$BODY" & done | sort | uniq -c
wait
N=$(docker compose exec -T postgres psql -U payflow -d payflow -Atc "select count(*) from payments where merchant_id='stack1'")
[ "$N" = 1 ] && ok "exactly 1 payment row for 20 parallel requests" || bad "payments=$N"
[ "$(cat /tmp/par/r* | sort -u | wc -l)" = 1 ] && ok "all 20 responses byte-identical" || bad "responses differ"
R=$(docker compose exec -T redis redis-cli --scan --pattern 'idem:stack1:*' | wc -l); [ "$R" -ge 1 ] && ok "redis holds the replay cache entry" || bad "redis empty"

say "postgres container restarted mid-flight (25 payments in progress)"
for i in $(seq 1 25); do curl -s -o /dev/null -X POST $B/v1/payments -H "Authorization: Bearer $KEY" -H "Idempotency-Key: fl-$i" -d "{\"kind\":\"collection\",\"provider\":\"bank\",\"amount\":$((100000+i*100)),\"currency\":\"KES\",\"destination\":\"1234567855$((i%2))5\"}"; done
docker compose restart postgres >/dev/null 2>&1
for i in $(seq 1 30); do curl -fsS $B/readyz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS $B/readyz | grep -q ready && ok "app reconnected to postgres after its restart" || bad "app did not recover"
sleep 12
docker compose exec -T postgres psql -U payflow -d payflow -Atc "select status, count(*) from payments where merchant_id='stack1' group by 1 order by 1" | sed 's/^/  info  /'
INV=$(curl -fsS $B/admin/ledger/invariants -H "$A" | js 'd["ok"]'); [ "$INV" = True ] && ok "ledger invariants hold after DB restart" || bad "invariants: $INV"
D=$(docker compose exec -T postgres psql -U payflow -d payflow -Atc "select count(*) from (select reference from ledger_transactions group by 1 having count(*)>1) x"); [ "$D" = 0 ] && ok "no double postings" || bad "double postings: $D"

say "app SIGKILLed from outside -> restart policy + data durability"
BEFORE=$(docker compose exec -T postgres psql -U payflow -d payflow -Atc "select count(*) from payments")
kill -9 $(docker inspect -f '{{.State.Pid}}' payflow-payflow-1)   # external SIGKILL, like the OOM killer
sleep 6
S=$(docker inspect -f '{{.State.Status}} restarts={{.RestartCount}}' payflow-payflow-1); echo "  info  container state after kill: $S"
for i in $(seq 1 20); do curl -fsS $B/readyz >/dev/null 2>&1 && break; sleep 1; done
curl -fsS $B/readyz | grep -q ready && ok "app serving again after SIGKILL" || bad "app not back (policy did not restart it?)"
AFTER=$(docker compose exec -T postgres psql -U payflow -d payflow -Atc "select count(*) from payments")
[ "$BEFORE" = "$AFTER" ] && ok "no payment rows lost ($AFTER)" || bad "rows $BEFORE -> $AFTER"
curl -fsS $B/v1/balance -H "Authorization: Bearer $KEY" | sed 's/^/  info  balance: /'
INV=$(curl -fsS $B/admin/ledger/invariants -H "$A" | js 'd["ok"]'); [ "$INV" = True ] && ok "ledger invariants hold after SIGKILL" || bad "invariants: $INV"

say "graceful shutdown on SIGTERM (docker stop)"
T0=$(date +%s); docker stop -t 15 payflow-payflow-1 >/dev/null; T1=$(date +%s)
EC=$(docker inspect -f '{{.State.ExitCode}}' payflow-payflow-1)
[ "$EC" = 0 ] && ok "exit code 0 in $((T1-T0))s" || bad "exit code $EC"
docker compose logs payflow 2>&1 | grep -q '"shutting down"' && ok "logged orderly shutdown" || bad "no shutdown log"
docker compose logs payflow 2>&1 | grep '"level":"ERROR"' | cut -c1-260 | sed 's/^/  info  ERROR line: /'
docker compose down -v >/dev/null 2>&1
