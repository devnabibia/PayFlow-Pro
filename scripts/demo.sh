#!/usr/bin/env bash
# End-to-end tour of the PayFlow platform against a running instance (docker compose up, or `go run .`).
#   ./scripts/demo.sh        # uses http://localhost:8080
set -euo pipefail
BASE=${BASE:-http://localhost:8080}
ADMIN=${ADMIN_TOKEN:-dev-admin-token}
M=demo-$RANDOM
A="Authorization: Bearer $ADMIN"
j() { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }
say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
wait_for() { # wait_for <payment id> <key header>
  for i in $(seq 1 30); do
    S=$(curl -fsS $BASE/v1/payments/$1 -H "$2" | j 'd["payment"]["status"]')
    [ "$S" = succeeded ] || [ "$S" = failed ] && { echo "$S"; return; }; sleep 1
  done; echo timeout
}

say "1. onboard a merchant (pending KYC: it cannot move money yet)"
KEY=$(curl -fsS -X POST $BASE/admin/merchants -H "$A" \
  -d "{\"id\":\"$M\",\"name\":\"Demo Shop\",\"status\":\"pending_kyc\"}" | j 'd["api_key"]')
AUTH="Authorization: Bearer $KEY"
BODY='{"kind":"collection","provider":"mpesa","amount":1000000,"currency":"KES","destination":"254712349999","reference":"INV-001"}'
echo "payment before approval -> HTTP $(curl -s -o /dev/null -w '%{http_code}' -X POST $BASE/v1/payments -H "$AUTH" -H 'Idempotency-Key: k0' -d "$BODY")  (403 expected)"
curl -fsS -X PATCH $BASE/admin/merchants/$M -H "$A" -d '{"status":"active","kyc_note":"documents verified","auto_refund_duplicates":true}' >/dev/null
echo "approved by an operator (recorded in the audit log)"

say "2. pricing: what would KES 10,000 cost on this merchant's plan?"
curl -fsS "$BASE/v1/fees/quote?provider=mpesa&amount=1000000" -H "$AUTH"; echo

say "3. M-Pesa collection of KES 10,000, sent twice with one Idempotency-Key"
for i in 1 2; do
  curl -fsS -i -X POST $BASE/v1/payments -H "$AUTH" -H "Idempotency-Key: $M-1" -d "$BODY" | grep -Ei '^(HTTP|Idempotent-Replayed)' | tr -d '\r'
done
ID=$(curl -fsS -X POST $BASE/v1/payments -H "$AUTH" -H "Idempotency-Key: $M-1" -d "$BODY" | j 'd["id"]')
echo "settled: $(wait_for $ID "$AUTH")"

say "4. the customer pays the SAME invoice twice by mistake: automatic refund"
curl -fsS -X POST $BASE/v1/payments -H "$AUTH" -H "Idempotency-Key: $M-dup" -d "$BODY" >/dev/null
sleep 4
curl -fsS "$BASE/v1/payments?limit=5" -H "$AUTH" | j '"\n".join("{kind:10} {origin:15} {status:10} amount={amount}".format(**p) for p in d["data"])'

say "5. partial refund of KES 2,500 to the customer (idempotent)"
RID=$(curl -fsS -X POST $BASE/v1/payments/$ID/refunds -H "$AUTH" -H "Idempotency-Key: $M-ref" -d '{"amount":250000,"reason":"goods returned"}' | j 'd["id"]')
echo "refund: $(wait_for $RID "$AUTH")"

say "6. a payout of KES 1,000 to a bank account"
PID=$(curl -fsS -X POST $BASE/v1/payments -H "$AUTH" -H "Idempotency-Key: $M-po" \
  -d '{"kind":"payout","provider":"bank","amount":100000,"currency":"KES","destination":"123456789999"}' | j 'd["id"]')
echo "payout: $(wait_for $PID "$AUTH")"

say "7. wallet statement (running balance)"
curl -fsS $BASE/v1/wallet/entries -H "$AUTH" | j '"\n".join("{type:13} {amount:>9}  balance {balance_after:>9}".format(**e) for e in d["data"])'

say "8. settlement report (reconciled to the ledger)"
curl -fsS $BASE/v1/reports/settlement -H "$AUTH" | j '"opening={0} closing={1} reconciles={2}\ncollections={3}\nrefunds={4} payouts={5}".format(d["opening_balance"],d["closing_balance"],d["reconciles"],d["collections"],d["refunds"],d["payouts"])'

say "9. platform view for the operator: revenue, balances owed, partner positions"
curl -fsS $BASE/admin/reports/platform -H "$A" | j '"fee_revenue={0} merchant_balances={1} provider_positions={2} open_alerts={3}".format(d["fee_revenue"],d["total_merchant_balances"],d["provider_positions"],d["open_alerts"])'

say "10. ledger invariants (debits == credits everywhere)"
curl -fsS $BASE/admin/ledger/invariants -H "$A"; echo
