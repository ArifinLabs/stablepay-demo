package webhook

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/arifintahu/stablepay-demo/internal/money"
	"github.com/arifintahu/stablepay-demo/internal/store"
	"github.com/arifintahu/stablepay-demo/internal/testutil"
)

func TestBackoff(t *testing.T) {
	base, max := 10*time.Second, time.Hour
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second}
	for i, w := range want {
		if got := Backoff(i+1, base, max, 0.5); got != w { // jitter 0.5 = no change
			t.Errorf("attempt %d: %v, want %v", i+1, got, w)
		}
	}
	if got := Backoff(30, base, max, 0.5); got != max {
		t.Errorf("cap: %v", got)
	}
	lo, hi := Backoff(1, base, max, 0), Backoff(1, base, max, 0.999999)
	if lo != 8*time.Second || hi < 11*time.Second || hi > 12*time.Second {
		t.Errorf("jitter range %v..%v", lo, hi)
	}
}

func dispatcherEnv(t *testing.T, url string) (*store.Store, *Dispatcher, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testutil.Postgres(t, "stablepay_test_webhook"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q := st.Q()
	tok := store.Token{ID: "evm:1:USDC", Chain: "evm:1", Symbol: "USDC", Contract: "0x1", Decimals: 6}
	if err := q.UpsertToken(ctx, tok); err != nil {
		t.Fatal(err)
	}
	m, err := q.CreateMerchant(ctx, "shop", []byte("k"), url, string(secret))
	if err != nil {
		t.Fatal(err)
	}
	inv, _, err := q.CreateInvoice(ctx, store.Invoice{ID: uuid.New(), MerchantID: m.ID, Token: tok,
		Amount: money.MustParse("1"), DepositAddress: "0xa", DerivationIndex: 0, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	ev := store.Event{ID: uuid.New(), MerchantID: m.ID, InvoiceID: inv.ID, Type: "invoice.confirmed", Payload: []byte(`{"type":"invoice.confirmed"}`)}
	if err := q.InsertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.BaseDelay = -time.Hour // retries are due immediately in tests
	return st, d, inv.ID
}

func TestDispatcherSignsAndDelivers(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.Store(Verify(secret, r.Header.Get(HeaderSignature), body, time.Now(), DefaultTolerance) == nil &&
			r.Header.Get(HeaderEventID) != "" && r.Header.Get(HeaderEventType) == "invoice.confirmed")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	st, d, invID := dispatcherEnv(t, srv.URL)
	if n, err := d.DeliverDue(context.Background()); err != nil || n != 1 {
		t.Fatalf("deliver: %d %v", n, err)
	}
	if ok, _ := got.Load().(bool); !ok {
		t.Fatal("receiver could not verify the request")
	}
	ds, _ := st.Q().InvoiceDeliveries(context.Background(), invID)
	if ds[0].Status != "delivered" || ds[0].Attempts != 1 {
		t.Fatalf("delivery = %+v", ds[0])
	}
}

func TestDispatcherRetriesThenGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "http://example.invalid/", http.StatusFound) // redirects count as failures
	}))
	defer srv.Close()
	st, d, invID := dispatcherEnv(t, srv.URL)
	d.MaxAttempts = 3
	ctx := context.Background()
	for range 5 {
		if _, err := d.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ds, _ := st.Q().InvoiceDeliveries(ctx, invID)
	if ds[0].Status != "failed" || ds[0].Attempts != 3 || calls.Load() != 3 {
		t.Fatalf("delivery = %+v after %d calls", ds[0], calls.Load())
	}
}

func TestDispatcherRecoversAfterFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	st, d, invID := dispatcherEnv(t, srv.URL)
	ctx := context.Background()
	d.DeliverDue(ctx) //nolint:errcheck
	d.DeliverDue(ctx) //nolint:errcheck
	ds, _ := st.Q().InvoiceDeliveries(ctx, invID)
	if ds[0].Status != "delivered" || ds[0].Attempts != 2 {
		t.Fatalf("delivery = %+v", ds[0])
	}
}
