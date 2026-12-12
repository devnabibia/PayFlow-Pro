package payments

import (
	"context"
	"database/sql"

	"github.com/example/payflow/internal/ledger"
)

// Chart of accounts (codes carry the currency so a code is never ambiguous):
//
//	provider:<name>:clearing:<cur>   asset      money the provider holds/owes us
//	merchant:<id>:wallet:<cur>       liability  what we owe a merchant
//	system:payouts_in_flight:<cur>   liability  funds held while a payout is pending
//	revenue:fees:<cur>               revenue    our fee income
func walletCode(merchant, cur string) string   { return "merchant:" + merchant + ":wallet:" + cur }
func clearingCode(provider, cur string) string { return "provider:" + provider + ":clearing:" + cur }
func holdCode(cur string) string               { return "system:payouts_in_flight:" + cur }
func feesCode(cur string) string               { return "revenue:fees:" + cur }

func ensureAccounts(ctx context.Context, tx *sql.Tx, p *Payment) error {
	specs := []ledger.AccountSpec{
		{Code: walletCode(p.MerchantID, p.Currency), Name: p.MerchantID + " wallet", Type: "liability", NormalSide: "C", Currency: p.Currency},
		{Code: clearingCode(p.Provider, p.Currency), Name: p.Provider + " clearing", Type: "asset", NormalSide: "D", Currency: p.Currency, AllowOverdraft: true},
		{Code: holdCode(p.Currency), Name: "payouts in flight", Type: "liability", NormalSide: "C", Currency: p.Currency},
		{Code: feesCode(p.Currency), Name: "fee revenue", Type: "revenue", NormalSide: "C", Currency: p.Currency},
	}
	for _, s := range specs {
		if err := ledger.EnsureAccount(ctx, tx, s); err != nil {
			return err
		}
	}
	return nil
}

func refHold(id string) string        { return "payment:" + id + ":hold" }
func refHoldRelease(id string) string { return "payment:" + id + ":hold-release" }
func refSettle(id string) string      { return "payment:" + id + ":settle" }
func refReversal(id string) string    { return "payment:" + id + ":reversal" }

// postHold reserves the funds for an outgoing payment (payout or refund) and recognises
// its fee: Dr wallet (amount+fee) / Cr payouts-in-flight (amount) / Cr fees (fee).
// If the payment later fails, the whole hold is reversed, fee included.
// Fails with ledger.ErrInsufficientFunds if the wallet can't cover amount+fee.
func postHold(ctx context.Context, tx *sql.Tx, p *Payment) error {
	_, err := ledger.Post(ctx, tx, ledger.Posting{
		Reference: refHold(p.ID), Description: string(p.Kind) + " hold", Currency: p.Currency,
		Entries: []ledger.Entry{
			{Account: walletCode(p.MerchantID, p.Currency), Amount: p.Amount + p.Fee},
			{Account: holdCode(p.Currency), Amount: -p.Amount},
			{Account: feesCode(p.Currency), Amount: -p.Fee},
		},
	})
	return err
}

// postSettle books a successful payment.
//
//	collection: Dr provider clearing (amount) / Cr merchant wallet (amount-fee) / Cr fees (fee)
//	payout/refund: Dr payouts-in-flight (amount) / Cr provider clearing (amount)
func postSettle(ctx context.Context, tx *sql.Tx, p *Payment) error {
	var entries []ledger.Entry
	if p.Kind == KindCollection {
		entries = []ledger.Entry{
			{Account: clearingCode(p.Provider, p.Currency), Amount: p.Amount},
			{Account: walletCode(p.MerchantID, p.Currency), Amount: -(p.Amount - p.Fee)},
			{Account: feesCode(p.Currency), Amount: -p.Fee},
		}
	} else {
		entries = []ledger.Entry{
			{Account: holdCode(p.Currency), Amount: p.Amount},
			{Account: clearingCode(p.Provider, p.Currency), Amount: -p.Amount},
		}
	}
	_, err := ledger.Post(ctx, tx, ledger.Posting{
		Reference: refSettle(p.ID), Description: string(p.Kind) + " settled", Currency: p.Currency, Entries: entries,
	})
	return err
}
