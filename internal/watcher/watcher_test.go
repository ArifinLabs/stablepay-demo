package watcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ArifinLabs/stablepay-demo/internal/chain"
	"github.com/ArifinLabs/stablepay-demo/internal/invoice"
	"github.com/ArifinLabs/stablepay-demo/internal/ledger"
	"github.com/ArifinLabs/stablepay-demo/internal/money"
	"github.com/ArifinLabs/stablepay-demo/internal/store"
	"github.com/ArifinLabs/stablepay-demo/internal/testutil"
)

// ---- a fake chain with controllable reorgs ----

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const blockTime = 12 * time.Second

type fakeBlock struct {
	ref       chain.BlockRef
	transfers []chain.Transfer
}

type fakeChain struct {
	mu     sync.Mutex
	blocks []fakeBlock // index = height
	fork   int
}

func newFakeChain() *fakeChain {
	c := &fakeChain{}
	c.blocks = []fakeBlock{{ref: chain.BlockRef{Number: 0, Hash: "0xgenesis", Time: t0}}}
	return c
}

// mine appends one block holding the given transfers (token, to, amount).
func (c *fakeChain) mine(transfers ...chain.Transfer) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	parent := c.blocks[len(c.blocks)-1].ref
	n := parent.Number + 1
	ref := chain.BlockRef{Number: n, Hash: fmt.Sprintf("0xf%d-b%d", c.fork, n), ParentHash: parent.Hash, Time: t0.Add(time.Duration(n) * blockTime)}
	for i := range transfers {
		transfers[i].BlockNumber, transfers[i].BlockHash, transfers[i].LogIndex = n, ref.Hash, uint(i)
		transfers[i].TxHash = fmt.Sprintf("0xtx-%s-%d", ref.Hash, i)
	}
	c.blocks = append(c.blocks, fakeBlock{ref: ref, transfers: transfers})
	return n
}

func (c *fakeChain) mineN(n int) {
	for range n {
		c.mine()
	}
}

// reorg drops every block from height n up; new blocks get new hashes.
func (c *fakeChain) reorg(n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blocks = c.blocks[:n]
	c.fork++
}

func (c *fakeChain) ID() string { return "fake:1" }

func (c *fakeChain) Head(context.Context) (chain.BlockRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocks[len(c.blocks)-1].ref, nil
}

func (c *fakeChain) BlockAt(_ context.Context, n uint64) (chain.BlockRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n >= uint64(len(c.blocks)) {
		return chain.BlockRef{}, chain.ErrBlockNotFound
	}
	return c.blocks[n].ref, nil
}

func (c *fakeChain) Transfers(_ context.Context, from, to uint64, tokens []string) ([]chain.Transfer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []chain.Transfer
	for n := from; n <= to && n < uint64(len(c.blocks)); n++ {
		for _, t := range c.blocks[n].transfers {
			for _, tok := range tokens {
				if t.Token == tok {
					out = append(out, t)
				}
			}
		}
	}
	return out, nil
}

func (c *fakeChain) BalanceAt(context.Context, string, string, uint64) (money.Amount, error) {
	return money.Zero, errors.New("not used")
}

func (c *fakeChain) CanonicalAddress(a string) (string, error) { return a, nil }

// ---- fixtures ----

var (
	usdt = store.Token{ID: "fake:1:USDT", Chain: "fake:1", Symbol: "USDT", Contract: "0xusdt", Decimals: 6}
	usdc = store.Token{ID: "fake:1:USDC", Chain: "fake:1", Symbol: "USDC", Contract: "0xusdc", Decimals: 6}
)

type env struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	chain *fakeChain
	w     *Watcher
	m     store.Merchant
}

func setup(t *testing.T, cfg Config) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testutil.Postgres(t, "stablepay_test_watcher"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []store.Token{usdt, usdc} {
		if err := st.Q().UpsertToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
	}
	m, err := st.Q().CreateMerchant(ctx, "shop", []byte("k"), "http://example.invalid/hook", "whsec_x")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, st: st, chain: newFakeChain(), m: m}
	e.w = e.newWatcher(cfg)
	return e
}

func (e *env) newWatcher(cfg Config) *Watcher {
	w, err := New(e.chain, e.st, []store.Token{usdt, usdc}, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func defaultCfg() Config {
	return Config{Confirmations: 3, ReorgWindow: 10, BatchSize: 100, PollInterval: time.Millisecond, StartBlock: 1}
}

func (e *env) invoice(amount string, expiresAt time.Time) store.Invoice {
	e.t.Helper()
	idx, _ := e.st.Q().NextDerivationIndex(e.ctx)
	inv, _, err := e.st.Q().CreateInvoice(e.ctx, store.Invoice{
		ID: uuid.New(), MerchantID: e.m.ID, Token: usdt, Amount: money.MustParse(amount),
		DepositAddress: fmt.Sprintf("0xdeposit%d", idx), DerivationIndex: idx, ExpiresAt: expiresAt,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return inv
}

func pay(tok store.Token, to, amount string) chain.Transfer {
	return chain.Transfer{Token: tok.Contract, From: "0xpayer", To: to, Amount: money.MustParse(amount)}
}

// sync ticks until caught up.
func (e *env) sync() {
	e.t.Helper()
	for range 100 {
		caughtUp, err := e.w.Tick(e.ctx)
		if err != nil {
			e.t.Fatalf("tick: %v", err)
		}
		if caughtUp {
			return
		}
	}
	e.t.Fatal("never caught up")
}

func (e *env) status(id uuid.UUID) store.Invoice {
	e.t.Helper()
	inv, err := e.st.Q().Invoice(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return inv
}

func (e *env) events(id uuid.UUID) []string {
	e.t.Helper()
	evs, err := e.st.Q().InvoiceEvents(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func (e *env) expect(id uuid.UUID, status invoice.Status, events ...string) {
	e.t.Helper()
	if got := e.status(id).Status; got != status {
		e.t.Fatalf("status = %s, want %s", got, status)
	}
	if got := e.events(id); fmt.Sprint(got) != fmt.Sprint(events) {
		e.t.Fatalf("events = %v, want %v", got, events)
	}
}

func (e *env) depositBalance(inv store.Invoice, tok store.Token) string {
	e.t.Helper()
	b, err := e.st.Q().AccountBalanceAt(e.ctx, ledger.DepositAccount(tok.ID, inv.DepositAddress), 1<<62)
	if err != nil {
		e.t.Fatal(err)
	}
	return b.String()
}

// ---- tests ----

func TestHappyPathConfirmsAndPostsLedger(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))

	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000"))
	e.chain.mine(pay(usdt, "0xsomeoneelse", "999")) // not ours
	e.sync()
	e.expect(inv.ID, invoice.Detected, "invoice.detected")
	if b := e.depositBalance(inv, usdt); b != "0" {
		t.Fatalf("ledger posted before confirmation: %s", b)
	}

	e.chain.mine() // block 3: transfer in block 1 now has 3 confirmations
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.confirmed")
	if b := e.depositBalance(inv, usdt); b != "2500000" {
		t.Fatalf("deposit balance = %s", b)
	}
	if got := e.status(inv.ID).PaidOnTime.String(); got != "2500000" {
		t.Fatalf("paid_on_time = %s", got)
	}
	d, c, _ := e.st.Q().TrialBalance(e.ctx)
	if d.Cmp(c) != 0 {
		t.Fatalf("trial balance %s != %s", d, c)
	}
	ds, _ := e.st.Q().InvoiceDeliveries(e.ctx, inv.ID)
	if len(ds) != 2 || ds[0].Status != "pending" {
		t.Fatalf("deliveries = %+v", ds)
	}
}

func TestRestartIsIdempotent(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000"))
	e.sync()
	e.chain.mineN(3)
	e.sync()

	// A new process with the same database: nothing is processed twice.
	e.w = e.newWatcher(defaultCfg())
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.confirmed")
	if b := e.depositBalance(inv, usdt); b != "2500000" {
		t.Fatalf("deposit balance after restart = %s", b)
	}

	// Rewinding the cursor (as if the last batch was never committed) and
	// replaying it must not duplicate transfers, ledger entries or events.
	if err := e.st.Q().SetCursor(e.ctx, e.chain.ID(), store.Cursor{Block: 0, Hash: "0xgenesis"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Q().DeleteBlocksAbove(e.ctx, e.chain.ID(), 0); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Q().SaveBlock(e.ctx, e.chain.ID(), store.BlockRow{Number: 0, Hash: "0xgenesis"}); err != nil {
		t.Fatal(err)
	}
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.confirmed")
	if b := e.depositBalance(inv, usdt); b != "2500000" {
		t.Fatalf("deposit balance after replay = %s", b)
	}
}

func TestShallowReorgRevertsDetection(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))
	e.chain.mine()
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000")) // block 2
	e.sync()
	e.expect(inv.ID, invoice.Detected, "invoice.detected")

	// Block 2 is replaced by a block without the payment.
	e.chain.reorg(2)
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.Pending, "invoice.detected", "invoice.reverted")
	live, _ := e.st.Q().LiveTransfers(e.ctx, inv.ID)
	if len(live) != 0 {
		t.Fatalf("orphaned transfer still live: %+v", live)
	}

	// The payer's transaction is re-included later and confirms normally.
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000"))
	e.sync()
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.reverted", "invoice.detected", "invoice.confirmed")
	if b := e.depositBalance(inv, usdt); b != "2500000" {
		t.Fatalf("deposit balance = %s (orphaned transfer must not be posted)", b)
	}
}

func TestReorgReplacingTransferWithSameAmountInSameHeight(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000"))
	e.sync()
	e.chain.reorg(1)
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000")) // same height, new block hash
	e.chain.mineN(2)
	e.sync()
	if s := e.status(inv.ID).Status; s != invoice.Confirmed {
		t.Fatalf("status = %s", s)
	}
	if b := e.depositBalance(inv, usdt); b != "2500000" {
		t.Fatalf("deposit balance = %s, want exactly one payment", b)
	}
}

func TestDeepReorgHalts(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000"))
	e.sync()
	e.chain.mineN(3)
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.confirmed")

	e.chain.reorg(1) // removes the confirmed payment
	e.chain.mineN(5)
	_, err := e.w.Tick(e.ctx)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("err = %v, want ErrHalt", err)
	}
	// Nothing was changed by the refused tick.
	e.expect(inv.ID, invoice.Confirmed, "invoice.detected", "invoice.confirmed")
}

func TestExpiryAndLatePayment(t *testing.T) {
	e := setup(t, defaultCfg())
	// Expires between block 4 (t0+48s) and block 5 (t0+60s).
	inv := e.invoice("2500000", t0.Add(50*time.Second))
	e.chain.mineN(6) // head 6: confirmed tip is block 4, still before expiry
	e.sync()
	e.expect(inv.ID, invoice.Pending)

	e.chain.mine() // head 7: confirmed tip block 5 is after expiry
	e.sync()
	e.expect(inv.ID, invoice.Expired, "invoice.expired")

	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000")) // block 8, late
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.LatePaid, "invoice.expired", "invoice.late_paid")
	if got := e.status(inv.ID).PaidLate.String(); got != "2500000" {
		t.Fatalf("paid_late = %s", got)
	}
}

func TestCatchUpDoesNotExpireOnTimePayment(t *testing.T) {
	cfg := defaultCfg()
	cfg.BatchSize = 2 // force many ticks
	e := setup(t, cfg)
	inv := e.invoice("2500000", t0.Add(50*time.Second)) // expires after block 4
	e.chain.mineN(3)
	e.chain.mine(pay(usdt, inv.DepositAddress, "2500000")) // block 4, on time
	e.chain.mineN(20)                                      // the watcher was down for all of this
	e.sync()
	e.expect(inv.ID, invoice.Confirmed, "invoice.confirmed")
}

func TestUnderpaidThenWrongTokenAndExtraFunds(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(50*time.Second))
	e.chain.mine(pay(usdt, inv.DepositAddress, "1000000")) // block 1, partial
	e.chain.mine(pay(usdc, inv.DepositAddress, "1500000")) // block 2, wrong token
	e.sync()
	e.chain.mineN(5) // head 7, tip 5 > expiry
	e.sync()
	// Both confirm in the same tick: the status event comes first.
	e.expect(inv.ID, invoice.Underpaid, "invoice.detected", "invoice.underpaid", "invoice.funds_received")
	if got := e.status(inv.ID).PaidOnTime.String(); got != "1000000" {
		t.Fatalf("paid_on_time = %s (wrong token must not count)", got)
	}
	// Both tokens are in the ledger: they are really at our address.
	if a, b := e.depositBalance(inv, usdt), e.depositBalance(inv, usdc); a != "1000000" || b != "1500000" {
		t.Fatalf("ledger usdt %s usdc %s", a, b)
	}
}

func TestOverpaidAndFundsAfterTerminal(t *testing.T) {
	e := setup(t, defaultCfg())
	inv := e.invoice("2500000", t0.Add(time.Hour))
	e.chain.mine(pay(usdt, inv.DepositAddress, "3000000"))
	e.sync()
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.Overpaid, "invoice.detected", "invoice.overpaid")

	e.chain.mine(pay(usdt, inv.DepositAddress, "1"))
	e.chain.mineN(2)
	e.sync()
	e.expect(inv.ID, invoice.Overpaid, "invoice.detected", "invoice.overpaid", "invoice.funds_received")
	if b := e.depositBalance(inv, usdt); b != "3000001" {
		t.Fatalf("deposit balance = %s", b)
	}
}

func TestSecondWatcherWaitsForLock(t *testing.T) {
	e := setup(t, defaultCfg())
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_, _ = e.st.WithLock(ctx, "stablepay:watcher:"+e.chain.ID(), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	ok, err := e.st.WithLock(ctx, "stablepay:watcher:"+e.chain.ID(), func() error { return nil })
	close(release)
	if err != nil || ok {
		t.Fatalf("second watcher got the lock: ok=%v err=%v", ok, err)
	}
}
