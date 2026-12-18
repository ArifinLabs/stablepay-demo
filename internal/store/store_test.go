package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ArifinLabs/stablepay-demo/internal/invoice"
	"github.com/ArifinLabs/stablepay-demo/internal/money"
	"github.com/ArifinLabs/stablepay-demo/internal/testutil"
)

func open(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, testutil.Postgres(t, "stablepay_test_store"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

var tok = Token{ID: "evm:31337:USDT", Chain: "evm:31337", Symbol: "USDT", Contract: "0x0000000000000000000000000000000000000001", Decimals: 6}

func seed(t *testing.T, s *Store) (Merchant, Invoice) {
	t.Helper()
	ctx := context.Background()
	q := s.Q()
	if err := q.UpsertToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	m, err := q.CreateMerchant(ctx, "shop", []byte("hash-"+uuid.NewString()), "http://localhost/hook", "whsec_x")
	if err != nil {
		t.Fatal(err)
	}
	idx, _ := q.NextDerivationIndex(ctx)
	inv, created, err := q.CreateInvoice(ctx, Invoice{
		ID: uuid.New(), MerchantID: m.ID, Token: tok, Amount: money.MustParse("2500000"),
		DepositAddress: "0xaddr" + uuid.NewString()[:8], DerivationIndex: idx,
		ExpiresAt: time.Now().Add(time.Hour), IdempotencyKey: "order-" + uuid.NewString(),
	})
	if err != nil || !created {
		t.Fatalf("create invoice: %v %v", created, err)
	}
	return m, inv
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := open(t)
	applied, err := s.Migrate(context.Background())
	if err != nil || len(applied) != 0 {
		t.Fatalf("second migrate applied %v, err %v", applied, err)
	}
}

func TestInvoiceRoundTripAndIdempotency(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	m, inv := seed(t, s)
	if inv.Status != invoice.Pending || inv.Amount.String() != "2500000" || inv.Token.Decimals != 6 {
		t.Fatalf("round trip: %+v", inv)
	}

	again := inv
	again.ID = uuid.New()
	again.DepositAddress = "0xother"
	again.DerivationIndex = 999
	got, created, err := s.Q().CreateInvoice(ctx, again)
	if err != nil || created || got.ID != inv.ID {
		t.Fatalf("same key should return original: %v %v %v", got.ID, created, err)
	}

	again.Amount = money.MustParse("1")
	if _, _, err := s.Q().CreateInvoice(ctx, again); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different amount, same key: err = %v", err)
	}
	if _, err := s.Q().MerchantByAPIKeyHash(ctx, []byte("nope")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	_ = m
}

func TestUpdateInvoiceStateGuardsOldStatus(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	_, inv := seed(t, s)
	q := s.Q()
	if err := q.UpdateInvoiceState(ctx, inv.ID, invoice.Pending, invoice.Detected, money.Zero, money.Zero); err != nil {
		t.Fatal(err)
	}
	// A writer that still thinks it is pending must fail, not overwrite.
	if err := q.UpdateInvoiceState(ctx, inv.ID, invoice.Pending, invoice.Expired, money.Zero, money.Zero); err == nil {
		t.Fatal("stale update succeeded")
	}
}

func insertTransfer(t *testing.T, s *Store, inv Invoice, block uint64, amount string) {
	t.Helper()
	ok, err := s.Q().InsertTransfer(context.Background(), TransferRow{
		Chain: tok.Chain, BlockNumber: block, BlockHash: "0xblock" + uuid.NewString()[:6], BlockTime: time.Now(),
		TxHash: "0xtx", LogIndex: 0, TokenID: tok.ID, From: "0xfrom", To: inv.DepositAddress,
		Amount: money.MustParse(amount), InvoiceID: inv.ID,
	})
	if err != nil || !ok {
		t.Fatalf("insert transfer: %v %v", ok, err)
	}
}

func TestLedgerRejectsUnbalancedJournal(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	_, inv := seed(t, s)
	insertTransfer(t, s, inv, 10, "2500000")
	tr, err := s.Q().ConfirmUpTo(ctx, tok.Chain, 10)
	if err != nil || len(tr) != 1 {
		t.Fatalf("confirm: %v %v", tr, err)
	}
	err = s.Tx(ctx, func(q Q) error {
		_, err := q.PostJournal(ctx, tr[0].ID, inv.ID, "bad", []Entry{
			{AccountCode: "asset:x", AccountKind: "asset", TokenID: tok.ID, Direction: 'D', Amount: money.MustParse("2500000")},
			{AccountCode: "liability:y", AccountKind: "liability", TokenID: tok.ID, Direction: 'C', Amount: money.MustParse("2499999")},
		})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "unbalanced") {
		t.Fatalf("unbalanced journal committed: %v", err)
	}
}

func TestLedgerIsAppendOnlyAndIdempotent(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	_, inv := seed(t, s)
	insertTransfer(t, s, inv, 10, "2500000")
	tr, _ := s.Q().ConfirmUpTo(ctx, tok.Chain, 10)
	entries := []Entry{
		{AccountCode: "asset:deposit", AccountKind: "asset", TokenID: tok.ID, Direction: 'D', Amount: money.MustParse("2500000")},
		{AccountCode: "liability:merchant", AccountKind: "liability", TokenID: tok.ID, Direction: 'C', Amount: money.MustParse("2500000")},
	}
	for i, want := range []bool{true, false} {
		var posted bool
		err := s.Tx(ctx, func(q Q) (err error) {
			posted, err = q.PostJournal(ctx, tr[0].ID, inv.ID, "payment", entries)
			return err
		})
		if err != nil || posted != want {
			t.Fatalf("post #%d: posted=%v err=%v", i, posted, err)
		}
	}
	bal, err := s.Q().AccountBalanceAt(ctx, "asset:deposit", 10)
	if err != nil || bal.String() != "2500000" {
		t.Fatalf("balance = %s, %v", bal, err)
	}
	if bal, _ := s.Q().AccountBalanceAt(ctx, "asset:deposit", 9); !bal.IsZero() {
		t.Fatalf("balance before the block = %s, want 0", bal)
	}
	d, c, _ := s.Q().TrialBalance(ctx)
	if d.Cmp(c) != 0 {
		t.Fatalf("trial balance %s != %s", d, c)
	}
	if _, err := s.Q().db.Exec(ctx, `UPDATE ledger_entries SET amount = 1`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("update allowed: %v", err)
	}
	if _, err := s.Q().db.Exec(ctx, `DELETE FROM ledger_journals`); err == nil {
		t.Fatal("delete allowed")
	}
}

func TestOrphanAndConfirm(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	_, inv := seed(t, s)
	insertTransfer(t, s, inv, 10, "1")
	insertTransfer(t, s, inv, 20, "2")
	q := s.Q()
	if _, err := q.ConfirmUpTo(ctx, tok.Chain, 10); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.CountConfirmedAbove(ctx, tok.Chain, 5); n != 1 {
		t.Fatalf("confirmed above 5 = %d", n)
	}
	ids, err := q.OrphanAbove(ctx, tok.Chain, 15)
	if err != nil || len(ids) != 1 || ids[0] != inv.ID {
		t.Fatalf("orphan: %v %v", ids, err)
	}
	live, _ := q.LiveTransfers(ctx, inv.ID)
	if len(live) != 1 || live[0].Amount.String() != "1" || live[0].State != "confirmed" {
		t.Fatalf("live = %+v", live)
	}
}

func TestDeliveryLeaseAndRetry(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	m, inv := seed(t, s)
	ev := Event{ID: uuid.New(), MerchantID: m.ID, InvoiceID: inv.ID, Type: "invoice.detected", Payload: []byte(`{}`)}
	if err := s.Q().InsertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	ds, err := s.Q().ClaimDeliveries(ctx, 10, time.Minute)
	if err != nil || len(ds) != 1 || ds[0].URL != "http://localhost/hook" {
		t.Fatalf("claim: %+v %v", ds, err)
	}
	// Leased: a second dispatcher sees nothing.
	if ds2, _ := s.Q().ClaimDeliveries(ctx, 10, time.Minute); len(ds2) != 0 {
		t.Fatalf("leased delivery claimed twice: %+v", ds2)
	}
	if err := s.Q().MarkAttemptFailed(ctx, ev.ID, 500, "boom", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	ds, _ = s.Q().ClaimDeliveries(ctx, 10, time.Minute)
	if len(ds) != 1 || ds[0].Attempts != 1 {
		t.Fatalf("retry claim: %+v", ds)
	}
	if err := s.Q().MarkDelivered(ctx, ev.ID, 204); err != nil {
		t.Fatal(err)
	}
	st, _ := s.Q().InvoiceDeliveries(ctx, inv.ID)
	if len(st) != 1 || st[0].Status != "delivered" || st[0].Attempts != 2 {
		t.Fatalf("status = %+v", st)
	}
}

func TestAdvisoryLockIsExclusive(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	ok, err := s.WithLock(ctx, "k", func() error {
		inner, err := s.WithLock(ctx, "k", func() error { return nil })
		if err != nil || inner {
			t.Errorf("second lock: ok=%v err=%v", inner, err)
		}
		return nil
	})
	if err != nil || !ok {
		t.Fatalf("first lock: ok=%v err=%v", ok, err)
	}
}
