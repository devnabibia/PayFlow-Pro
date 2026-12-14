# PayFlow: a payment infrastructure platform for Kenya

One API for businesses to collect and send money over **M-Pesa** and **bank** rails, with the
back-office a payments business needs underneath it: a double-entry **ledger**, **refunds**,
**reconciliation**, **settlement** and **reports**, **transaction monitoring**, **webhooks**,
**multi-merchant** accounts with KYC gating, and **pricing and billing** (per-transaction fees and
monthly subscriptions).

It is built around correctness under failure: networks drop, providers send callbacks twice or never,
workers crash and clients retry. None of that may create or lose money, and the test suite proves it.

```bash
go run .                  # needs PostgreSQL; creates its own database. See "Running it"
./scripts/demo.sh         # a guided tour of every feature below
```

> **Read [docs/COMPLIANCE.md](docs/COMPLIANCE.md) before taking real money.** Payment services in
> Kenya are regulated by the Central Bank. The software is designed to run as a technology layer on an
> **authorised partner** (the partner holds the money; PayFlow instructs and records), but whether that is
> permitted for your business is a legal question, and the note lists what is *not* built.

## What it does

| Capability | How it works |
|---|---|
| **M-Pesa collection** | STK Push via Daraja (real adapter + simulator). Callbacks, status-query fallback, duplicate/late/lost callback handling. |
| **Bank integration** | A `Provider` interface; a simulated bank ships, a real bank is one adapter. |
| **Payouts** | To bank accounts and, via Daraja **B2C**, to M-Pesa numbers (RSA-encrypted `SecurityCredential`). Funds are held before anything is sent. |
| **Automated refunds** | Full or partial refunds back to the original payer, idempotent, reserved from the balance up front and released if the provider fails. **Duplicate payments** (same invoice paid twice) can be refunded automatically, with the platform's fee returned. |
| **Ledger & wallets** | Append-only double-entry ledger; the database itself rejects unbalanced or edited entries. Balances are *obligations owed by the partner*, not custody. Wallet statement with running balance. |
| **Reconciliation** | Compares ledger and payments to provider statements: missing, duplicate, amount and status mismatches. Scheduled or on demand. Continuous ledger-invariant audit. |
| **Settlement & reports** | Automatic daily sweep of each merchant's balance to *their own* account. A settlement statement **derived from the ledger and cross-checked to an independently computed closing balance**; CSV export; platform report for operators. |
| **Transaction monitoring** | Amount, velocity, structuring, new-destination-payout, burst, failure-ratio and refund-ratio rules; flag or block; alert workflow. Customer-behaviour alerts stay internal. |
| **Webhooks** | Transactional outbox, HMAC-signed, retries with jittered backoff, dead-letter and manual retry, SSRF guard. |
| **Multi-merchant** | Merchant lifecycle `pending_kyc → active → suspended → closed`, multiple scoped API keys (read/full) with lockout protection, per-merchant plan, settlement and monitoring settings, immutable audit log. |
| **Business model** | Per-merchant **plans**: fixed + percentage fee per provider and kind with floor/cap, optional **monthly subscription** invoiced and collected from the balance. Fee quotes before you transact. |

## Architecture

```mermaid
flowchart LR
    M[Merchant systems] -- "one API + Idempotency-Key" --> API
    API -- "1 tx: key, plan fee, risk rules, payment, hold" --> PG[(PostgreSQL: ledger, payments, audit)]
    API -. "replay cache, rate limit" .-> R[(Redis)]
    PG --> W[Workers: initiate, poll status, settle, bill, monitor]
    W -- "STK push / B2C / transfer" --> P[Authorised partner rails: M-Pesa Daraja, bank]
    P -- "async callbacks" --> API
    PG -- "outbox" --> WH[Webhook dispatcher] -- "signed" --> M
    REC[Reconciliation + ledger audit] --> PG
    REC -. "partner statements" .-> P
```

| Package | Responsibility |
|---|---|
| `internal/ledger` | Double-entry ledger, invariant audit |
| `internal/payments` | State machine, creation, refunds, callbacks, settlement, workers |
| `internal/pricing` | Plans and fee arithmetic (exact integer maths, property-tested) |
| `internal/monitoring` | Risk rules and aggregate sweeps |
| `internal/billing` | Subscription invoices |
| `internal/reports` | Settlement statements, CSV, platform report |
| `internal/provider` | Daraja (STK, B2C, status), simulator, provider interface |
| `internal/recon` | Statement matching and discrepancies |
| `internal/webhook`, `idempotency`, `cache`, `jobs`, `metrics`, `api`, `db`, `config` | Supporting pieces |

## How it makes money

Fees are set by a **plan** assigned to each merchant (`PUT /admin/plans/{id}`), and are *snapshotted onto each
payment*, so changing a plan never rewrites history.

```json
{ "name": "Growth", "monthly_fee": 500000, "rules": [
  {"provider": "mpesa", "kind": "collection", "fixed": 1000, "bps": 100, "min": 2000, "max": 50000},
  {"provider": "*",     "kind": "collection", "bps": 50},
  {"provider": "*",     "kind": "payout",     "fixed": 5000} ] }
```

* Collections: fee deducted at source (merchant is credited `amount − fee`). Payouts and refunds: the fee is added on top and
  is returned if the payout fails. Percentages round half up; a collection fee can never exceed the amount.
* **Subscriptions**: invoiced once per merchant per month, collected from the balance by a ledger posting. A merchant who cannot
  pay is never pushed negative: the invoice stays open and is retried.
* Fees on an automatically refunded duplicate payment are returned to the merchant.
* Revenue is tracked in ledger accounts (`revenue:fees`, `revenue:subscriptions`), and the test suite checks that fee revenue
  equals the sum of fees on settled payments to the cent.
* **Not modelled:** what your partner charges you. The platform report shows revenue, not margin.
* How your fees actually reach you from the partner is a matter for your partner agreement.

## Running it

### Just `go run .`
```bash
go run .
```
Requires Go 1.22+ and a PostgreSQL server. With no configuration PayFlow connects to
`postgres://payflow:payflow@localhost:5432/payflow`, **creates the database if missing**, migrates it, and serves on `:8080`
with simulated M-Pesa and bank. No Postgres? `docker run -d --name payflow-pg -e POSTGRES_USER=payflow -e POSTGRES_PASSWORD=payflow -p 5432:5432 postgres:16`.
Configuration goes in a `.env` file (copy `.env.example`); real environment variables win. For an existing shared Postgres database, set `DB_SCHEMA` to a dedicated schema (PayFlow-Pro uses `payflow_pro` on the shared Supabase `payflow` project); its migrations and tables are then created there instead of `public`. Flags: `-role=api|worker|all`.

### Docker
```bash
docker compose up --build -d      # Postgres, Redis, the app on http://localhost:8080
./scripts/demo.sh
```
If port 5432/6379/8080 is taken, an earlier PayFlow (often this stack) is probably already running: `docker ps`, `docker compose down`,
or `PG_PORT=15432 docker compose up -d`, or run a second copy with `HTTP_ADDR=:8081`.

### Windows (PowerShell)
Use `$env:NAME="value"; go run .`, `curl.exe` (plain `curl` is an alias), and `.\scripts\demo.ps1`. The start-up banner prints PowerShell-ready
commands. (`demo.ps1` could not be run where this was developed: treat it as untested.)

### Simulator numbers
The last four digits of a phone/account number choose the outcome: `9999` always succeeds (used by the demos), `1111` declined,
`2222` succeeds but the callback is never sent, `3333` three callbacks, `0001` rejected; anything else is random (`SIM_FAIL_RATE`, `SIM_DROP_RATE`, `SIM_DUPLICATE_RATE`).

### Real M-Pesa sandbox
Create a Daraja app; expose the server (e.g. `ngrok http 8080`); set `PROVIDER_MODE=daraja`, `MPESA_CONSUMER_KEY/SECRET`, `MPESA_PASSKEY`,
`PUBLIC_BASE_URL`. For **payouts, settlements and refunds on M-Pesa** also set `MPESA_INITIATOR_NAME`, `MPESA_INITIATOR_PASSWORD`
and `MPESA_CERT_PATH` (Safaricom's public certificate). Without them M-Pesa payouts/refunds are refused up front rather than left stuck.

## Merchant onboarding

- Public application page: `GET /onboard`.
- Public plan list: `GET /v1/onboarding/plans`.
- Submit an application: `POST /v1/onboarding/applications`.
- Applications are stored separately from merchant accounts with status `submitted`; no API key or payment capability is issued until an operator reviews and approves the application.

## Merchant dashboard

The embedded merchant console is served from the API root (`/`) on the same origin, so no separate frontend service is required. Open `http://localhost:8080/` (or your deployed API URL), paste a merchant API key, and view the available balance, recent payments, wallet ledger entries and webhook endpoints. The console also supports creating/revoking scoped API keys (new secrets are shown once) and updating the merchant contact email and duplicate-collection refund preference. The key is stored in the browser's local storage for convenience; use a dedicated read-scoped key where possible and sign out on shared devices. The console calls the existing merchant API and does not bypass API authentication.

## Platform operator console

The separate operator console is available at `/operator` on the same API origin. Sign in with the server-side `ADMIN_TOKEN` (the token is held in session storage in that browser tab). Operators can review merchant status, approve pending-KYC merchants, suspend/reactivate accounts, create pending merchant accounts, inspect plans, review onboarding applications, and inspect the immutable audit log. The Billing tab lists subscription invoices, runs a selected monthly billing period, and allows an operator to void an open invoice; billing runs and invoice voids are audited. Merchant creation displays its API key once; copy it securely. The console does not expose raw settlement destinations or allow editing plan pricing. All privileged mutations use the authenticated `/admin/*` API.

## API

Merchant endpoints use `Authorization: Bearer <api key>`; `/admin/*` uses the admin token. Money is in **minor units** (150000 = KES 1,500.00).

| Area | Endpoints |
|---|---|
| Payments | `POST /v1/payments` (**`Idempotency-Key` required**) · `GET /v1/payments[?status&cursor&limit]` · `GET /v1/payments/{id}` |
| Refunds | `POST /v1/payments/{id}/refunds` (`{amount?, reason?}`, idempotent) · `GET /v1/payments/{id}/refunds` |
| Money views | `GET /v1/balance` · `GET /v1/wallet/entries` · `GET /v1/settlements` |
| Reports | `GET /v1/reports/settlement?from&to` · `GET /v1/reports/transactions.csv?from&to` |
| Pricing | `GET /v1/plan` · `GET /v1/fees/quote?provider&amount[&kind]` · `GET /v1/invoices[/{id}]` |
| Account | `GET/PATCH /v1/merchant` · `POST/GET /v1/api-keys` · `DELETE /v1/api-keys/{id}` · `GET /v1/alerts` · `GET /v1/notifications[?unread=true&limit=25]` · `PATCH /v1/notifications/{id}/read` · `POST /v1/notifications/read-all` |
| Webhooks | `POST/GET /v1/webhook-endpoints` · `GET /v1/webhook-deliveries` · `POST /v1/webhook-deliveries/{id}/retry` |
| Provider callbacks | `POST /v1/callbacks/{provider}/{token}` |
| Admin: merchants | `GET /admin/overview` · `POST/GET /admin/merchants` · `GET/PATCH /admin/merchants/{id}` · `GET /admin/audit-log` |
| Admin: pricing | `GET /admin/plans` · `PUT /admin/plans/{id}` · `GET /admin/invoices?period=YYYY-MM` · `POST /admin/billing/run?period=YYYY-MM` · `POST /admin/invoices/{id}/void` |
| Admin: operations | `POST /admin/settlements/run` · `POST /admin/payments/{id}/void` · `GET /admin/reports/platform` |
| Admin: risk & recon | `GET /admin/alerts` · `POST /admin/alerts/{id}/ack\|resolve` · `GET /admin/ledger/invariants` · `/admin/reconciliation/*` |
| Ops | `GET /metrics` (admin) · `/healthz` · `/readyz` |

Webhook events: `payment.succeeded|failed|reversed`, `refund.succeeded|failed`, `invoice.paid`. Signature: `X-PayFlow-Signature: t=<unix>,v1=<hmac_sha256(secret, "t.body")>`; delivery is at-least-once, so dedupe on `X-PayFlow-Event-Id` (see `scripts/webhook_receiver.py`).

## Failure modes and how they are handled

| Failure | Handling |
|---|---|
| Client retries / 100 identical requests at once | One payment: the idempotency key is claimed in the creating transaction; replays are byte-identical. Same for refunds. |
| Provider sends a callback 3×, late, early, or never | State machine + unique ledger references settle once; early callbacks wait in an inbox; lost ones are recovered by status polling. |
| STK push times out *after* sending | **Not retried** (a retry would prompt the customer twice): failed as "outcome unknown", flagged for review. Provably-unsent errors (refused connection, 429, 503, 401) are retried. |
| Refund / payout fails at the provider | Reservation released; for refunds the parent's refundable amount is restored so it can be retried. |
| Customer pays the same invoice twice | Optional automatic refund of the later payment, fee returned, at most one per parent (unique index), safe under races. |
| Postgres killed mid-burst | Retried requests with the same keys create exactly one payment each (crash test below). |
| Redis down | Cache and rate limiter fail open; Postgres stays authoritative. |
| Merchant suspended mid-request | Status is read `FOR SHARE` inside the creating transaction, so it cannot slip through. |
| Bug or tamper (unbalanced ledger, edited entry, edited balance) | Database triggers reject the first two; a continuous audit detects the third and flips `payflow_ledger_invariants_ok` to 0. |
| Webhook endpoint down / worker dies mid-delivery | Backoff, dead-letter, manual retry; leases make delivery at-least-once. |
| Billing run twice or concurrently | Unique invoice per merchant-month and unique ledger posting: exactly one charge. |
| Settlement run twice / failing payout | One settlement per merchant per day; failed ones free the day for a retry, capped at 3. |

## Operations

`GET /metrics` exports Prometheus metrics (request rates and latency, provider-call outcomes, queue depths and ages, open alerts by rule,
open invoices, failed settlements, `payflow_ledger_invariants_ok`). Suggested alerts: ledger invariant 0; oldest pending payment > 2 min;
oldest processing > 15 min; webhook backlog; unprocessed callbacks; open discrepancies; `provider_calls{result=~"ambiguous|error"}`.
Responses carry `X-Request-ID`. Provider callbacks can be restricted with `CALLBACK_ALLOWED_CIDRS` on top of the secret URL token.
Schedulers (minutes; `0` disables): settlement, billing, monitoring, invariants, reconciliation (off by default with the simulators), retention.

## Verification: what was actually run

| Check | Result |
|---|---|
| 89 automated tests: 24 unit (fee arithmetic with a 20,000-case property test, state machine, RSA credential round-trip, parsers, IP allow-list…) and 65 integration tests, each against a real Postgres, real workers and simulators | pass, `-race`, none skipped |
| Redis tests against a real Redis, including Redis completely down | pass |
| Real `MPesa` adapter (STK, **B2C with a verified RSA credential**, status query) against a Daraja-faithful mock | pass |
| **Upgrading a populated v1 database in place**: keys keep working, payments and ledger intact | pass |
| Real `Dockerfile` and `docker-compose.yml`: both migrations on a fresh database, the demo 6/6 with random failures on | pass |
| Crash test (`scripts/chaos.sh`): `kill -9` Postgres, push payments through the outage | exactly one payment per key, no duplicate postings, ledger intact |
| Container test (`scripts/stack_test.sh`): the real compose stack: parallel idempotency over the network, Postgres restarted mid-flight, app `SIGKILL`ed, graceful SIGTERM | all checks pass |

**Honest limits of that verification**
* **The real Safaricom sandbox and real bank APIs were never contacted** (no credentials and no network route). The Daraja adapter was exercised
  against a mock built from Safaricom's documentation; the mock is my reading of the docs, not Safaricom. B2C in particular should be tried
  in the sandbox before you rely on it.
* The Docker run used locally built stand-in base images under the real tags (no route to Docker Hub from the build sandbox); your first
  `docker compose up --build` against the real images is still the final test.
* `.github/workflows/ci.yml` runs the automated checks on pushes; `scripts/demo.ps1` has not been run.
* The simulators keep their state in memory; after a restart, reconciliation will flag payments the "provider" forgot.

<details><summary>Bugs found by testing and fixed</summary>

Daraja 429/401 treated as permanent rejections · blind retry after an ambiguous STK timeout · compose published Postgres on all interfaces ·
`ReconcileAll` ignored its default window · demo script raced `curl | head` · a demo that randomly failed on simulator declines ·
settlement retry cap keyed on creation time instead of settlement day · startup banner printed before the port was bound.
</details>

## Known limitations

* No KYC document handling, sanctions screening, case management or regulatory reporting (see [COMPLIANCE](docs/COMPLIANCE.md)).
* A single shared admin token; real deployments need named operators, MFA and role separation.
* No Airtel Money, cards, or real bank connector; one currency (KES) per deployment.
* Payout/settlement to M-Pesa is limited by B2C's per-transaction cap (KES 150,000 in the validation here): settle to a bank for larger balances.
* M-Pesa B2C results arrive only by callback (no synchronous status API is used); a lost callback leaves the payment `processing` and is flagged after 15 minutes.
* Daraja does not sign callbacks: the callback URL carries a secret token. Add Safaricom's source IP ranges to `CALLBACK_ALLOWED_CIDRS`.
* Monitoring thresholds are sensible defaults, not a compliance programme; concurrent requests can each slip just under a velocity threshold.
* The embedded merchant dashboard is an initial operational console. Merchant onboarding and the platform operator console are available; a hosted customer checkout experience remains a separate build phase.

## Layout
```
main.go  startup.go     entrypoint (api / worker / all) and start-up messages
internal/               ledger, payments, pricing, monitoring, billing, reports, provider, recon, webhook, jobs, metrics, api, db, config, cache, idempotency
internal/db/migrations/ 001_init.sql, 002_platform.sql
test/                   integration tests, Daraja mock
scripts/                demo.sh, demo.ps1, chaos.sh, stack_test.sh, webhook_receiver.py
docs/COMPLIANCE.md      licensing context, design for an authorised-partner model, gaps, questions for counsel
```
