// Package ledger holds the posting rules of the double-entry ledger.
//
// Each confirmed transfer into a deposit address posts one journal:
//
//	Dr  asset:deposit:<token>:<address>        (tokens we can see on chain)
//	Cr  liability:merchant:<merchant>:<token>  (what we owe the merchant)
//
// Every confirmed transfer is posted, whatever the invoice status (underpaid,
// late, wrong token): the tokens are at our address either way, so
// reconciliation must find them in the ledger. The invoice status tells the
// merchant what to do about them.
package ledger

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/arifintahu/stablepay-demo/internal/store"
)

// DepositAccount is the asset account of one deposit address for one token.
func DepositAccount(tokenID, address string) string {
	return "asset:deposit:" + tokenID + ":" + address
}

// MerchantAccount is what the service owes a merchant in one token.
func MerchantAccount(merchantID uuid.UUID, tokenID string) string {
	return "liability:merchant:" + merchantID.String() + ":" + tokenID
}

// Entries returns the balanced entries for a confirmed transfer.
func Entries(t store.TransferRow, merchantID uuid.UUID) []store.Entry {
	return []store.Entry{
		{AccountCode: DepositAccount(t.TokenID, t.To), AccountKind: "asset", TokenID: t.TokenID, Direction: 'D', Amount: t.Amount},
		{AccountCode: MerchantAccount(merchantID, t.TokenID), AccountKind: "liability", TokenID: t.TokenID, Direction: 'C', Amount: t.Amount},
	}
}

// PostTransfer posts a confirmed transfer once. Call it inside the same
// transaction that confirms the transfer.
func PostTransfer(ctx context.Context, q store.Q, t store.TransferRow, merchantID uuid.UUID) (bool, error) {
	if t.State != "confirmed" {
		return false, fmt.Errorf("ledger: transfer %d is %s, only confirmed transfers are posted", t.ID, t.State)
	}
	memo := fmt.Sprintf("transfer %s#%d into %s", t.TxHash, t.LogIndex, t.To)
	return q.PostJournal(ctx, t.ID, t.InvoiceID, memo, Entries(t, merchantID))
}
