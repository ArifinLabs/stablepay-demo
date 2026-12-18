// Package view is the public JSON shape of an invoice, shared by the REST API
// and webhook payloads so a merchant parses one format.
package view

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/arifintahu/stablepay-demo/internal/money"
	"github.com/arifintahu/stablepay-demo/internal/store"
)

type Invoice struct {
	ID             uuid.UUID    `json:"id"`
	Status         string       `json:"status"`
	Chain          string       `json:"chain"`
	Token          string       `json:"token"`
	TokenContract  string       `json:"token_contract"`
	Decimals       int          `json:"decimals"`
	Amount         money.Amount `json:"amount"`         // minor units, as a string
	AmountDisplay  string       `json:"amount_display"` // e.g. "2.500000"; for humans only
	Received       money.Amount `json:"received"`       // confirmed, on time + late
	PaidOnTime     money.Amount `json:"paid_on_time"`
	PaidLate       money.Amount `json:"paid_late"`
	DepositAddress string       `json:"deposit_address"`
	ExpiresAt      time.Time    `json:"expires_at"`
	CreatedAt      time.Time    `json:"created_at"`
}

func FromStore(i store.Invoice) Invoice {
	return Invoice{
		ID: i.ID, Status: string(i.Status), Chain: i.Token.Chain, Token: i.Token.Symbol,
		TokenContract: i.Token.Contract, Decimals: i.Token.Decimals,
		Amount: i.Amount, AmountDisplay: i.Amount.Format(i.Token.Decimals),
		Received: i.PaidOnTime.Add(i.PaidLate), PaidOnTime: i.PaidOnTime, PaidLate: i.PaidLate,
		DepositAddress: i.DepositAddress, ExpiresAt: i.ExpiresAt.UTC(), CreatedAt: i.CreatedAt.UTC(),
	}
}

// Transfer is included in invoice.funds_received events.
type Transfer struct {
	TxHash      string       `json:"tx_hash"`
	LogIndex    uint         `json:"log_index"`
	BlockNumber uint64       `json:"block_number"`
	Token       string       `json:"token_id"`
	Amount      money.Amount `json:"amount"`
}

// Event is the webhook body.
type Event struct {
	ID             uuid.UUID `json:"id"`
	Type           string    `json:"type"`
	CreatedAt      time.Time `json:"created_at"`
	PreviousStatus string    `json:"previous_status,omitempty"`
	Data           Invoice   `json:"data"`
	Transfer       *Transfer `json:"transfer,omitempty"`
}

// NewEvent builds the store row and its JSON payload together.
func NewEvent(typ string, inv store.Invoice, previous string, tr *Transfer, now time.Time) (store.Event, error) {
	e := Event{ID: uuid.New(), Type: typ, CreatedAt: now.UTC(), PreviousStatus: previous, Data: FromStore(inv), Transfer: tr}
	b, err := json.Marshal(e)
	if err != nil {
		return store.Event{}, err
	}
	return store.Event{ID: e.ID, MerchantID: inv.MerchantID, InvoiceID: inv.ID, Type: typ, Payload: b}, nil
}
