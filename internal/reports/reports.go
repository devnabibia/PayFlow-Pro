// Package reports builds settlement statements and platform summaries.
//
// A merchant's settlement report is derived from the LEDGER (the wallet account's entries),
// not from the payments table, and is cross-checked: the opening balance plus every
// classified movement must equal an independently computed closing balance. If anything
// moved the wallet that the report cannot classify, Reconciles is false and Unclassified
// says by how much, rather than silently dropping it.
package reports

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "time/tzdata" // Africa/Nairobi must resolve even in minimal containers
)

// Location is the business timezone used to cut days and months (East Africa Time, UTC+3).
var Location = mustLoad("Africa/Nairobi")

func mustLoad(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		return time.FixedZone("EAT", 3*3600)
	}
	return l
}

// ParseRange turns inclusive YYYY-MM-DD dates into a half-open [from,to) interval in EAT.
// Empty values default to the last 7 days ending today.
func ParseRange(from, to string, now time.Time) (time.Time, time.Time, error) {
	today := now.In(Location)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, Location)
	f, t := today.AddDate(0, 0, -6), today
	var err error
	if from != "" {
		if f, err = time.ParseInLocation("2006-01-02", from, Location); err != nil {
			return f, t, fmt.Errorf("from must be YYYY-MM-DD")
		}
	}
	if to != "" {
		if t, err = time.ParseInLocation("2006-01-02", to, Location); err != nil {
			return f, t, fmt.Errorf("to must be YYYY-MM-DD")
		}
	}
	if t.Before(f) {
		return f, t, fmt.Errorf("to must not be before from")
	}
	if t.Sub(f) > 366*24*time.Hour {
		return f, t, fmt.Errorf("range too large (max 366 days)")
	}
	return f, t.AddDate(0, 0, 1), nil
}

type Totals struct {
	Count int   `json:"count"`
	Gross int64 `json:"gross"`
	Fees  int64 `json:"fees"`
	Net   int64 `json:"net"`
}

type DayRow struct {
	Date        string `json:"date"`
	Collections Totals `json:"collections"`
	Refunds     int64  `json:"refunds"`
	Payouts     int64  `json:"payouts"`
	Settlements int64  `json:"settlements"`
}

type ProviderRow struct {
	Provider string `json:"provider"`
	Totals
}

// SettlementReport is the merchant-facing statement for a period.
type SettlementReport struct {
	MerchantID string `json:"merchant_id"`
	Currency   string `json:"currency"`
	From       string `json:"from"`
	To         string `json:"to"` // inclusive
	Timezone   string `json:"timezone"`

	OpeningBalance   int64  `json:"opening_balance"`
	Collections      Totals `json:"collections"` // net = credited to the wallet
	Refunds          Totals `json:"refunds"`     // gross = sent back to customers, fees = refund fees
	Payouts          Totals `json:"payouts"`     // manual payouts; gross = sent, fees = payout fees
	Settlements      Totals `json:"settlements"` // automatic payouts of the balance
	SubscriptionFees int64  `json:"subscription_fees"`
	FeeReturns       int64  `json:"fee_returns"` // fees given back on duplicate payments
	Adjustments      int64  `json:"adjustments"` // administrative voids
	ClosingBalance   int64  `json:"closing_balance"`

	Unclassified int64 `json:"unclassified"` // movement the report could not attribute (should be 0)
	Reconciles   bool  `json:"reconciles"`   // opening + movements == independently computed closing

	ByProvider []ProviderRow `json:"by_provider"`
	ByDay      []DayRow      `json:"by_day"`
}

func walletCode(merchant, cur string) string { return "merchant:" + merchant + ":wallet:" + cur }

// Settlement computes the report for [from,to).
func Settlement(ctx context.Context, db *sql.DB, merchantID, currency string, from, to time.Time) (*SettlementReport, error) {
	code := walletCode(merchantID, currency)
	var accountID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE code=$1`, code).Scan(&accountID); err != nil {
		if err == sql.ErrNoRows { // a merchant with no activity yet still gets a (zero) report
			return emptyReport(merchantID, currency, from, to), nil
		}
		return nil, err
	}
	rep := emptyReport(merchantID, currency, from, to)

	// natural (credit-normal) balance = -SUM(amount)
	bal := func(at time.Time) (int64, error) {
		var v int64
		err := db.QueryRowContext(ctx, `SELECT COALESCE(-SUM(amount),0) FROM ledger_entries WHERE account_id=$1 AND created_at < $2`, accountID, at).Scan(&v)
		return v, err
	}
	var err error
	if rep.OpeningBalance, err = bal(from); err != nil {
		return nil, err
	}
	closing, err := bal(to)
	if err != nil {
		return nil, err
	}
	rep.ClosingBalance = closing

	rows, err := db.QueryContext(ctx, `
		SELECT t.reference, -e.amount, (e.created_at AT TIME ZONE 'Africa/Nairobi')::date::text,
		       COALESCE(p.kind,''), COALESCE(p.origin,''), COALESCE(p.amount,0), COALESCE(p.fee,0), COALESCE(p.provider,'')
		  FROM ledger_entries e
		  JOIN ledger_transactions t ON t.id = e.transaction_id
		  LEFT JOIN payments p ON t.reference LIKE 'payment:%' AND p.id::text = split_part(t.reference, ':', 2)
		 WHERE e.account_id=$1 AND e.created_at >= $2 AND e.created_at < $3
		 ORDER BY e.id`, accountID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	days := map[string]*DayRow{}
	day := func(d string) *DayRow {
		if days[d] == nil {
			days[d] = &DayRow{Date: d}
		}
		return days[d]
	}
	providers := map[string]*ProviderRow{}
	var movement int64

	for rows.Next() {
		var ref, date, kind, origin, provider string
		var delta, amount, fee int64
		if err := rows.Scan(&ref, &delta, &date, &kind, &origin, &amount, &fee, &provider); err != nil {
			return nil, err
		}
		movement += delta
		d := day(date)
		parts := strings.Split(ref, ":")
		switch {
		case len(parts) == 3 && parts[0] == "payment" && parts[2] == "settle" && kind == "collection":
			rep.Collections.Count++
			rep.Collections.Gross += amount
			rep.Collections.Fees += fee
			rep.Collections.Net += delta
			d.Collections.Count++
			d.Collections.Gross += amount
			d.Collections.Fees += fee
			d.Collections.Net += delta
			pr := providers[provider]
			if pr == nil {
				pr = &ProviderRow{Provider: provider}
				providers[provider] = pr
			}
			pr.Count++
			pr.Gross += amount
			pr.Fees += fee
			pr.Net += delta
		case len(parts) == 3 && parts[0] == "payment" && (parts[2] == "hold" || parts[2] == "hold-release"):
			sign := int64(1) // a release undoes its hold
			cnt := 1
			if parts[2] == "hold-release" {
				sign, cnt = -1, -1
			}
			var t *Totals
			var dayAmt *int64
			switch {
			case kind == "refund":
				t, dayAmt = &rep.Refunds, &d.Refunds
			case origin == "settlement":
				t, dayAmt = &rep.Settlements, &d.Settlements
			default:
				t, dayAmt = &rep.Payouts, &d.Payouts
			}
			t.Count += cnt
			t.Gross += sign * amount
			t.Fees += sign * fee
			t.Net += sign * (amount + fee)
			*dayAmt += sign * (amount + fee)
		case len(parts) == 3 && parts[0] == "payment" && parts[2] == "fee-return":
			rep.FeeReturns += delta
		case len(parts) == 3 && parts[0] == "payment" && parts[2] == "reversal":
			rep.Adjustments += delta
		case parts[0] == "invoice":
			rep.SubscriptionFees += -delta // stored as a positive charge
		default:
			rep.Unclassified += delta
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reversal postings of a voided collection undo its settlement: keep both visible.
	rep.Reconciles = rep.Unclassified == 0 && rep.OpeningBalance+movement == rep.ClosingBalance

	for _, p := range providers {
		rep.ByProvider = append(rep.ByProvider, *p)
	}
	sort.Slice(rep.ByProvider, func(i, j int) bool { return rep.ByProvider[i].Provider < rep.ByProvider[j].Provider })
	for _, d := range days {
		rep.ByDay = append(rep.ByDay, *d)
	}
	sort.Slice(rep.ByDay, func(i, j int) bool { return rep.ByDay[i].Date < rep.ByDay[j].Date })
	return rep, nil
}

func emptyReport(merchantID, currency string, from, to time.Time) *SettlementReport {
	return &SettlementReport{MerchantID: merchantID, Currency: currency, Timezone: Location.String(),
		From: from.In(Location).Format("2006-01-02"), To: to.AddDate(0, 0, -1).In(Location).Format("2006-01-02"),
		Reconciles: true, ByProvider: []ProviderRow{}, ByDay: []DayRow{}}
}

// maskDest hides the middle of a phone or account number in exports.
func maskDest(d string) string {
	if len(d) <= 6 {
		return strings.Repeat("*", len(d))
	}
	return d[:3] + strings.Repeat("*", len(d)-6) + d[len(d)-3:]
}

// WriteTransactionsCSV exports every payment created or settled in [from,to) for a merchant.
// Cells that start with = + - @ are prefixed with ' so a spreadsheet never executes them
// (CSV injection through a merchant-controlled reference or description).
func WriteTransactionsCSV(ctx context.Context, db *sql.DB, w io.Writer, merchantID string, from, to time.Time) error {
	rows, err := db.QueryContext(ctx, `
		SELECT id, (created_at AT TIME ZONE 'Africa/Nairobi')::text, COALESCE((settled_at AT TIME ZONE 'Africa/Nairobi')::text,''),
		       kind, origin, provider, destination, reference, amount, fee, currency, status,
		       COALESCE(provider_ref,''), COALESCE(provider_receipt,''), COALESCE(parent_payment_id::text,''), COALESCE(failure_reason,'')
		  FROM payments WHERE merchant_id=$1 AND ((created_at >= $2 AND created_at < $3) OR (settled_at >= $2 AND settled_at < $3))
		 ORDER BY created_at, id`, merchantID, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	cw := csv.NewWriter(w)
	cw.Write([]string{"payment_id", "created_at_eat", "settled_at_eat", "kind", "origin", "provider", "destination", "reference",
		"amount", "fee", "net_to_wallet", "currency", "status", "provider_ref", "receipt", "parent_payment_id", "failure_reason"})
	safe := func(s string) string {
		if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
			return "'" + s
		}
		return s
	}
	for rows.Next() {
		var id, created, settled, kind, origin, provider, dest, ref, cur, status, pref, receipt, parent, reason string
		var amount, fee int64
		if err := rows.Scan(&id, &created, &settled, &kind, &origin, &provider, &dest, &ref, &amount, &fee, &cur, &status, &pref, &receipt, &parent, &reason); err != nil {
			return err
		}
		net := amount - fee
		if kind != "collection" {
			net = -(amount + fee)
		}
		if status != "succeeded" && status != "reversed" {
			net = 0 // only settled money moves the wallet (holds on in-flight payouts are shown in the statement)
		}
		cw.Write([]string{id, created, settled, kind, origin, provider, maskDest(dest), safe(ref), strconv.FormatInt(amount, 10),
			strconv.FormatInt(fee, 10), strconv.FormatInt(net, 10), cur, status, pref, receipt, parent, safe(reason)})
	}
	cw.Flush()
	if err := rows.Err(); err != nil {
		return err
	}
	return cw.Error()
}

// PlatformRow is one merchant's line on the platform report.
type PlatformRow struct {
	MerchantID  string `json:"merchant_id"`
	Status      string `json:"status"`
	Collections int    `json:"collections"`
	Gross       int64  `json:"gross"`
	Fees        int64  `json:"fees"`
	Refunds     int64  `json:"refunds"`
	Payouts     int64  `json:"payouts"`
	Balance     int64  `json:"balance"`
}

type PlatformReport struct {
	From, To              string
	Merchants             []PlatformRow    `json:"merchants"`
	FeeRevenue            int64            `json:"fee_revenue"` // transaction fees earned (net of fees returned)
	SubscriptionRevenue   int64            `json:"subscription_revenue"`
	TotalMerchantBalances int64            `json:"total_merchant_balances"` // what the platform owes merchants
	ProviderPositions     map[string]int64 `json:"provider_positions"`      // clearing balances: amounts held at / owed by each partner
	OpenAlerts            int              `json:"open_alerts"`
	OpenDiscrepancies     int              `json:"open_discrepancies"`
}

// Platform summarises the whole business for operators and finance.
func Platform(ctx context.Context, db *sql.DB, currency string, from, to time.Time) (*PlatformReport, error) {
	rep := &PlatformReport{From: from.In(Location).Format("2006-01-02"), To: to.AddDate(0, 0, -1).In(Location).Format("2006-01-02"),
		Merchants: []PlatformRow{}, ProviderPositions: map[string]int64{}}
	rows, err := db.QueryContext(ctx, `
		SELECT m.id, m.status,
		   COALESCE(count(*) FILTER (WHERE p.kind='collection' AND p.status='succeeded' AND p.settled_at >= $1 AND p.settled_at < $2),0),
		   COALESCE(SUM(p.amount) FILTER (WHERE p.kind='collection' AND p.status='succeeded' AND p.settled_at >= $1 AND p.settled_at < $2),0),
		   COALESCE(SUM(p.fee) FILTER (WHERE p.kind='collection' AND p.status='succeeded' AND p.settled_at >= $1 AND p.settled_at < $2),0),
		   COALESCE(SUM(p.amount) FILTER (WHERE p.kind='refund' AND p.status='succeeded' AND p.settled_at >= $1 AND p.settled_at < $2),0),
		   COALESCE(SUM(p.amount) FILTER (WHERE p.kind='payout' AND p.status='succeeded' AND p.settled_at >= $1 AND p.settled_at < $2),0),
		   COALESCE((SELECT -a.balance FROM accounts a WHERE a.code = 'merchant:'||m.id||':wallet:'||$3),0)
		  FROM merchants m LEFT JOIN payments p ON p.merchant_id = m.id
		 GROUP BY m.id, m.status ORDER BY m.id`, from, to, currency)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r PlatformRow
		if err := rows.Scan(&r.MerchantID, &r.Status, &r.Collections, &r.Gross, &r.Fees, &r.Refunds, &r.Payouts, &r.Balance); err != nil {
			return nil, err
		}
		rep.TotalMerchantBalances += r.Balance
		rep.Merchants = append(rep.Merchants, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rev := func(code string) (int64, error) {
		var v int64
		err := db.QueryRowContext(ctx, `
			SELECT COALESCE(-SUM(e.amount),0) FROM ledger_entries e JOIN accounts a ON a.id=e.account_id
			 WHERE a.code=$1 AND e.created_at >= $2 AND e.created_at < $3`, code, from, to).Scan(&v)
		return v, err
	}
	if rep.FeeRevenue, err = rev("revenue:fees:" + currency); err != nil {
		return nil, err
	}
	if rep.SubscriptionRevenue, err = rev("revenue:subscriptions:" + currency); err != nil {
		return nil, err
	}
	prow, err := db.QueryContext(ctx, `SELECT code, balance FROM accounts WHERE code LIKE 'provider:%:clearing:%' AND currency=$1`, currency)
	if err != nil {
		return nil, err
	}
	defer prow.Close()
	for prow.Next() {
		var code string
		var b int64
		if err := prow.Scan(&code, &b); err != nil {
			return nil, err
		}
		rep.ProviderPositions[strings.Split(code, ":")[1]] = b
	}
	db.QueryRowContext(ctx, `SELECT count(*) FROM monitoring_alerts WHERE status='open'`).Scan(&rep.OpenAlerts)
	db.QueryRowContext(ctx, `SELECT count(*) FROM discrepancies WHERE NOT resolved`).Scan(&rep.OpenDiscrepancies)
	return rep, prow.Err()
}
