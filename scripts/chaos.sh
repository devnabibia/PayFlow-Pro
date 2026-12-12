#!/usr/bin/env bash
# Crash test against the docker compose stack (`docker compose up -d` first, simulator mode).
# Kills Postgres with SIGKILL, fires a burst of payments THROUGH the outage with stable
# idempotency keys, restarts Postgres, then checks that nothing was duplicated or lost.
#   ./scripts/chaos.sh [N=40]
set -uo pipefail
cd "$(dirname "$0")/.."
BASE=${BASE:-http://localhost:8080}; ADMIN=${ADMIN_TOKEN:-dev-admin-token}; N=${1:-40}; M=chaos-$RANDOM
q() { docker compose exec -T postgres psql -U payflow -d payflow -tAc "$1" | tr -d '\r'; }
KEY=$(curl -fsS -X POST $BASE/admin/merchants -H "Authorization: Bearer $ADMIN" -d "{\"id\":\"$M\",\"name\":\"Chaos\"}" | python3 -c 'import sys,json;print(json.load(sys.stdin)["api_key"])')

docker compose kill postgres >/dev/null && echo "postgres killed (SIGKILL) before the burst"
python3 scripts/chaos_burst.py "$KEY" "$N" & BP=$!
sleep 4; docker compose start postgres >/dev/null && echo "postgres restarted after 4s"
wait $BP; BURST=$?

# Dropped callbacks are recovered by the status poller, so allow a minute or two.
for i in $(seq 1 90); do
  n=$(q "select count(*) from payments where merchant_id='$M' and status in ('pending','processing')" 2>/dev/null || echo ?)
  [ "$n" = 0 ] && break; sleep 2
done
FAIL=0
check() { if [ "$2" = "$3" ]; then echo "PASS  $1 ($2)"; else echo "FAIL  $1: got $2, want $3"; FAIL=1; fi; }
check "burst accepted every request exactly once" "$BURST" 0
check "payments created"                         "$(q "select count(*) from payments where merchant_id='$M'")" "$N"
check "non-terminal payments left"               "$n" 0
check "duplicate ledger references"              "$(q "select count(*) from (select reference from ledger_transactions group by 1 having count(*)>1) x")" 0
check "settlements == succeeded payments"        "$(q "select count(*) from ledger_transactions t join payments p on t.reference='payment:'||p.id||':settle' where p.merchant_id='$M'")" "$(q "select count(*) from payments where merchant_id='$M' and status='succeeded'")"
check "wallet == sum of succeeded (amount-fee)"  "$(curl -fsS $BASE/v1/balance -H "Authorization: Bearer $KEY" | python3 -c 'import sys,json;print(json.load(sys.stdin)["available"].get("KES",0))')" "$(q "select coalesce(sum(amount-fee),0) from payments where merchant_id='$M' and status='succeeded'")"
check "ledger invariants ok"                     "$(curl -fsS $BASE/admin/ledger/invariants -H "Authorization: Bearer $ADMIN" | python3 -c 'import sys,json;print(json.load(sys.stdin)["ok"])')" True
exit $FAIL
