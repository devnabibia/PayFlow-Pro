# Operating PayFlow in Kenya: licensing, partners, and what the software does and doesn't cover

> **This is engineering documentation, not legal advice.** I am not a lawyer and I did not
> read the full statutes. Everything below that is about law comes from official CBK/Treasury
> documents and law-firm summaries I found in December 2026, and each point should be confirmed
> by Kenyan counsel before you take money from anyone. The software is a tool; whether and how
> you may run it as a business is a legal question.

## 1. What I found (and its limits)

| Point | Source type | Confidence |
|---|---|---|
| Under the **National Payment System Act, 2011** and the **NPS Regulations, 2014**, a person who is not a bank or financial institution and wants to provide payment services must apply to the **Central Bank of Kenya** for authorisation before starting business. | CBK legislation pages; law-firm licensing guide | Good, but confirm scope with counsel |
| Applicants for a payment service provider licence are expected to set up a **trust structure** (trust deed, trustee, trust account with a bank) for customer funds. | Law-firm licensing guide | Good; confirm current requirements |
| A **National Payment System Bill, 2026** was published for public consultation in September 2026 (comments closed 9 October). As described by CBK/Treasury documents and law-firm summaries, it would repeal the 2011 Act, introduce licence categories including a **"merchant acquirer"** (a provider through which merchants process payments), and tighten rules on **trust accounts and commingling of funds**. | CBK/Treasury drafts; law-firm summaries | It was a **proposal** in everything I found. **Check whether it has been enacted or changed.** |
| CBK has published **guidelines on cybersecurity for payment service providers** and **AML guidelines for mobile money**. | CBK site | Exists; applicability to your model is for counsel |

I did **not** verify: licence fees or minimum capital (figures differ between sources and the Bill
is a draft), whether a technology provider that only instructs a licensed partner needs its own
authorisation, record-retention periods, or Data Protection Act obligations. Those are the first
questions for your lawyer.

## 2. Two ways to operate, and what each implies for the design

**A. Technology layer on top of an authorised partner (what PayFlow is designed for).**
A licensed payment provider or bank is the one that holds and moves money (in its settlement or
trust accounts) and has the relationship with the merchants' funds; PayFlow instructs it, keeps the
books, and reports. In this model the platform should **never be the custodian of customer or
merchant money.** Whether this model is permitted without your own licence, and what your partner
contract must say, depends on facts and law that only counsel can assess.

**B. Become an authorised provider yourself.** Then licensing, trust-account, capital, governance
and reporting obligations apply to you directly, and the "merchant acquirer" category in the draft
Bill would be the likely home. PayFlow's ledger, reconciliation and audit trail are the
bookkeeping foundation, but they are not the licence.

## 3. How the software is built to support model A

| Principle | What PayFlow does |
|---|---|
| **The ledger records obligations; it is not custody.** | "Wallet" balances are what the partner owes each merchant. The double-entry ledger tracks money held *at the partner* (`provider:*:clearing`) against what is owed to merchants (`merchant:*:wallet`). There are no customer wallets, no merchant-to-merchant transfers, no stored-value products. |
| **Don't let balances accumulate.** | Automatic **daily settlement** sweeps each merchant's balance to *their own* verified bank account (`settlement_schedule: daily`). |
| **Money only goes to known places.** | Payouts go where the merchant sends them; **refunds only go back to the original payer** on the same rail; the settlement destination is **admin-only to change**, masked in merchant views and in the audit log. |
| **Know your merchant.** | New merchants can be created as `pending_kyc`; **they cannot create payments or refunds until an operator approves them.** Suspension and closure are enforced inside the payment transaction, not just at the API edge. |
| **Watch transactions.** | Rule-based monitoring (amount, velocity, structuring, new-destination payouts, failure and refund ratios) with flag or block actions, de-duplicated alerts and an open/acknowledged/resolved workflow that requires a note. |
| **Don't tip off.** | Alerts about *customer behaviour* are **internal only**; merchants see only operational alerts (burst, failure ratio, refund ratio). A blocked payment gets a deliberately generic error. Check this against your own AML obligations. |
| **Be able to show your work.** | An **immutable audit log** (the database rejects edits and deletes) of merchant lifecycle changes, plan changes, key revocations, alert handling, voids, billing and settlement runs. An append-only ledger. |
| **Reconcile against the partner.** | Statement ingestion and matching (missing, duplicate, amount/status mismatch), scheduled or on demand, plus continuous ledger-invariant auditing. |
| **Minimise data.** | Destinations are masked in CSV exports and audit entries; API keys and callback tokens are never logged; webhook secrets are shown once; exports neutralise spreadsheet formula injection. |

## 4. What a regulated operator would still need (not built)

These are real gaps, listed so nobody mistakes the software for a compliance programme:

* A **KYC/KYB workflow**: document capture and storage, identity verification, beneficial
  ownership, periodic review. PayFlow only has the *gate* (`pending_kyc` → `active`) and a free-text note.
* **Sanctions / PEP screening** of merchants and, where required, counterparties.
* **Suspicious-activity case management and reporting.** The monitoring produces alerts; escalating
  them, keeping case files and filing regulatory reports is a process you need to define.
* **Record retention** configured to the legal minimum for your licence (the built-in retention job
  prunes only webhook delivery attempts and processed callbacks, never ledger or payments).
* **Data protection**: registration, lawful basis, privacy notices, breach process. Phone numbers are personal data.
* **Security programme** against the CBK cybersecurity guidelines: penetration testing, access
  reviews, key management (the admin token here is a single shared secret and must be replaced by
  real identities and MFA before production).
* **Business continuity, independent audit, customer complaints handling, tariff disclosure.**
* **Partner cost accounting.** The platform report shows fee *revenue* but not what your partner
  charges you, so it is not a margin report.

## 5. Questions to put to counsel before launch

1. On the facts of our model, do we need our own CBK authorisation, or can we operate as a
   technology provider to an authorised partner? Does the answer change if the 2026 Bill is enacted?
2. What must the partner agreement say about who holds funds, who is the merchant of record, who
   performs KYC, and how and when our fees are paid to us?
3. Are balances held for merchants between a collection and settlement acceptable under the
   partner's licence, and for how long?
4. What are our monitoring, reporting and record-keeping duties for the merchants we onboard?
5. Which data-protection and cybersecurity obligations apply to us as processor/controller?
