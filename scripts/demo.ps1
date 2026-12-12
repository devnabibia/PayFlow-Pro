# End-to-end tour of PayFlow for Windows PowerShell 5.1 or PowerShell 7+.
#   .\scripts\demo.ps1                       # talks to http://localhost:8080
#   .\scripts\demo.ps1 -Base http://localhost:8081
# NOTE: written without access to a PowerShell interpreter and never executed. The bash
# version (demo.sh) is the tested one; report anything that does not run.
param(
    [string]$Base  = "http://localhost:8080",
    [string]$Admin = "dev-admin-token"
)
$ErrorActionPreference = "Stop"
$M = "demo-" + (Get-Random -Maximum 99999)
$adminH = @{ Authorization = "Bearer $Admin" }
function Say($text) { Write-Host ""; Write-Host "== $text" -ForegroundColor Cyan }
function Json($obj) { $obj | ConvertTo-Json -Compress -Depth 6 }
function Post($uri, $headers, $body) {
    Invoke-RestMethod -Method Post -Uri $uri -Headers $headers -ContentType "application/json" -Body (Json $body)
}
function WaitFor($id, $headers) {
    for ($i = 0; $i -lt 30; $i++) {
        $s = (Invoke-RestMethod -Uri "$Base/v1/payments/$id" -Headers $headers).payment.status
        if ($s -eq "succeeded" -or $s -eq "failed") { return $s }
        Start-Sleep -Seconds 1
    }
    return "timeout"
}

Say "1. onboard a merchant (pending KYC: it cannot move money yet)"
$m = Post "$Base/admin/merchants" $adminH @{ id = $M; name = "Demo Shop"; status = "pending_kyc" }
$auth = @{ Authorization = "Bearer $($m.api_key)" }
$body = @{ kind = "collection"; provider = "mpesa"; amount = 1000000; currency = "KES"; destination = "254712349999"; reference = "INV-001" }
try {
    Invoke-RestMethod -Method Post -Uri "$Base/v1/payments" -ContentType "application/json" -Body (Json $body) `
        -Headers @{ Authorization = $auth.Authorization; "Idempotency-Key" = "k0" } | Out-Null
    "unexpected: payment accepted before approval"
} catch { "payment before approval -> refused (expected): $($_.Exception.Response.StatusCode.value__)" }
Invoke-RestMethod -Method Patch -Uri "$Base/admin/merchants/$M" -Headers $adminH -ContentType "application/json" `
    -Body (Json @{ status = "active"; kyc_note = "documents verified"; auto_refund_duplicates = $true }) | Out-Null
"approved by an operator (recorded in the audit log)"

Say "2. pricing: what would KES 10,000 cost on this merchant's plan?"
Invoke-RestMethod -Uri "$Base/v1/fees/quote?provider=mpesa&amount=1000000" -Headers $auth | ConvertTo-Json

Say "3. M-Pesa collection of KES 10,000, sent twice with one Idempotency-Key"
$hdr = @{ Authorization = $auth.Authorization; "Idempotency-Key" = "$M-1" }
$r1 = Invoke-WebRequest -UseBasicParsing -Method Post -Uri "$Base/v1/payments" -Headers $hdr -ContentType "application/json" -Body (Json $body)
$r2 = Invoke-WebRequest -UseBasicParsing -Method Post -Uri "$Base/v1/payments" -Headers $hdr -ContentType "application/json" -Body (Json $body)
"first : HTTP $($r1.StatusCode) replayed: $($r1.Headers['Idempotent-Replayed'])"
"second: HTTP $($r2.StatusCode) replayed: $($r2.Headers['Idempotent-Replayed']) (same payment, not a second charge)"
$id = ($r1.Content | ConvertFrom-Json).id
"settled: $(WaitFor $id $auth)"

Say "4. the customer pays the SAME invoice twice: automatic refund"
Invoke-RestMethod -Method Post -Uri "$Base/v1/payments" -ContentType "application/json" -Body (Json $body) `
    -Headers @{ Authorization = $auth.Authorization; "Idempotency-Key" = "$M-dup" } | Out-Null
Start-Sleep -Seconds 4
(Invoke-RestMethod -Uri "$Base/v1/payments?limit=5" -Headers $auth).data | Format-Table kind, origin, status, amount

Say "5. partial refund of KES 2,500 to the customer (idempotent)"
$ref = Invoke-RestMethod -Method Post -Uri "$Base/v1/payments/$id/refunds" -ContentType "application/json" `
    -Headers @{ Authorization = $auth.Authorization; "Idempotency-Key" = "$M-ref" } -Body (Json @{ amount = 250000; reason = "goods returned" })
"refund: $(WaitFor $ref.id $auth)"

Say "6. a payout of KES 1,000 to a bank account"
$po = Invoke-RestMethod -Method Post -Uri "$Base/v1/payments" -ContentType "application/json" `
    -Headers @{ Authorization = $auth.Authorization; "Idempotency-Key" = "$M-po" } `
    -Body (Json @{ kind = "payout"; provider = "bank"; amount = 100000; currency = "KES"; destination = "123456789999" })
"payout: $(WaitFor $po.id $auth)"

Say "7. wallet statement (running balance)"
(Invoke-RestMethod -Uri "$Base/v1/wallet/entries" -Headers $auth).data | Format-Table type, amount, balance_after

Say "8. settlement report (reconciled to the ledger)"
$rep = Invoke-RestMethod -Uri "$Base/v1/reports/settlement" -Headers $auth
"opening=$($rep.opening_balance) closing=$($rep.closing_balance) reconciles=$($rep.reconciles)"
$rep.collections | ConvertTo-Json -Compress

Say "9. platform view for the operator"
$p = Invoke-RestMethod -Uri "$Base/admin/reports/platform" -Headers $adminH
"fee_revenue=$($p.fee_revenue) merchant_balances=$($p.total_merchant_balances) open_alerts=$($p.open_alerts)"

Say "10. ledger invariants (debits == credits everywhere)"
Invoke-RestMethod -Uri "$Base/admin/ledger/invariants" -Headers $adminH | ConvertTo-Json
