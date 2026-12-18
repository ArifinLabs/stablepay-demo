//go:build integration

// Package integration runs the whole service against a real local Anvil
// node and Postgres: real contracts, real logs, real reorgs (via Anvil
// snapshots), real HTTP webhooks. No testnet needed.
//
//	make test-integration
//
// Needs `anvil` on PATH (or ANVIL_URL), TEST_DATABASE_URL, and the contract
// artifacts from `forge build` in contracts/out.
package integration

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/arifintahu/stablepay-demo/internal/api"
	"github.com/arifintahu/stablepay-demo/internal/chain/evm"
	"github.com/arifintahu/stablepay-demo/internal/hdwallet"
	"github.com/arifintahu/stablepay-demo/internal/invoice"
	"github.com/arifintahu/stablepay-demo/internal/reconcile"
	"github.com/arifintahu/stablepay-demo/internal/store"
	"github.com/arifintahu/stablepay-demo/internal/testutil"
	"github.com/arifintahu/stablepay-demo/internal/watcher"
	"github.com/arifintahu/stablepay-demo/internal/webhook"
)

const (
	// Anvil's public dev keys: #0 deploys, #1 is the paying customer.
	deployerKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	payerKey    = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	adminToken  = "integration-admin-token"
	testXpub    = "xpub6DCoCpSuQZB2jawqnGMEPS63ePKWkwWPH4TU45Q7LPXWuNd8TMtVxRrgjtEshuqpK3mdhaWHPFsBngh5GFZaM6si3yZdUsT8ddYM3PwnATt"
	confs       = 3
)

func startAnvil(t *testing.T) string {
	t.Helper()
	if u := os.Getenv("ANVIL_URL"); u != "" {
		return u
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command("anvil", "--port", fmt.Sprint(port), "--silent")
	if err := cmd.Start(); err != nil {
		t.Skipf("anvil not available: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	for range 50 {
		if c, err := evm.Dial(context.Background(), url); err == nil {
			c.Close()
			return url
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("anvil did not start")
	return ""
}

type artifact struct {
	ABI      json.RawMessage `json:"abi"`
	Bytecode struct {
		Object string `json:"object"`
	} `json:"bytecode"`
}

func loadArtifact(t *testing.T) (abi.ABI, []byte) {
	t.Helper()
	b, err := os.ReadFile("../../contracts/out/MockStablecoin.sol/MockStablecoin.json")
	if err != nil {
		t.Skipf("contract artifact missing (run `forge build` in contracts/): %v", err)
	}
	var a artifact
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	parsed, err := abi.JSON(strings.NewReader(string(a.ABI)))
	if err != nil {
		t.Fatal(err)
	}
	code, err := hex.DecodeString(strings.TrimPrefix(a.Bytecode.Object, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return parsed, code
}

// chainEnv sends transactions and controls Anvil.
type chainEnv struct {
	t     *testing.T
	ctx   context.Context
	c     *evm.Client
	abi   abi.ABI
	nonce map[common.Address]uint64
	mu    sync.Mutex
}

func (e *chainEnv) key(hexKey string) *ecdsa.PrivateKey {
	k, err := crypto.HexToECDSA(hexKey)
	if err != nil {
		e.t.Fatal(err)
	}
	return k
}

func (e *chainEnv) send(hexKey string, to *common.Address, data []byte) *types.Receipt {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	k := e.key(hexKey)
	from := crypto.PubkeyToAddress(k.PublicKey)
	rpc := e.c.RPC()
	nonce, err := rpc.PendingNonceAt(e.ctx, from)
	if err != nil {
		e.t.Fatal(err)
	}
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID: new(big.Int).SetUint64(e.c.ChainID()), Nonce: nonce, To: to, Data: data,
		Gas: 3_000_000, GasFeeCap: big.NewInt(10_000_000_000), GasTipCap: big.NewInt(1_000_000_000),
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), k)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := rpc.SendTransaction(e.ctx, signed); err != nil {
		e.t.Fatal(err)
	}
	for range 50 {
		r, err := rpc.TransactionReceipt(e.ctx, signed.Hash())
		if err == nil {
			if r.Status != types.ReceiptStatusSuccessful {
				e.t.Fatalf("tx %s reverted", signed.Hash())
			}
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatal("tx not mined")
	return nil
}

func (e *chainEnv) deploy(code []byte, name, symbol string) string {
	args, err := e.abi.Pack("", name, symbol)
	if err != nil {
		e.t.Fatal(err)
	}
	r := e.send(deployerKey, nil, append(append([]byte{}, code...), args...))
	return r.ContractAddress.Hex()
}

func (e *chainEnv) call(hexKey, token, method string, args ...any) {
	e.t.Helper()
	data, err := e.abi.Pack(method, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	to := common.HexToAddress(token)
	e.send(hexKey, &to, data)
}

// pay mints test tokens to the customer and transfers them to an address.
func (e *chainEnv) pay(token, to string, amount int64) {
	payer := crypto.PubkeyToAddress(e.key(payerKey).PublicKey)
	e.call(payerKey, token, "mint", payer, big.NewInt(amount))
	e.call(payerKey, token, "transfer", common.HexToAddress(to), big.NewInt(amount))
}

func (e *chainEnv) rpc(result any, method string, args ...any) {
	e.t.Helper()
	if err := e.c.RPC().Client().CallContext(e.ctx, result, method, args...); err != nil {
		e.t.Fatalf("%s: %v", method, err)
	}
}

func (e *chainEnv) mine(n int) { e.rpc(nil, "anvil_mine", fmt.Sprintf("0x%x", n)) }

// receiver records webhooks after verifying their signatures.
type receiver struct {
	mu     sync.Mutex
	secret []byte
	events []string
	bad    int
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	if webhook.Verify(r.secret, req.Header.Get(webhook.HeaderSignature), body, time.Now(), webhook.DefaultTolerance) != nil {
		r.bad++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &ev)
	r.events = append(r.events, ev.Data.ID[:8]+":"+ev.Type)
	w.WriteHeader(http.StatusNoContent)
}

func (r *receiver) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func TestEndToEndOnAnvil(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	parsedABI, code := loadArtifact(t)
	rpcURL := startAnvil(t)

	c, err := evm.Dial(ctx, rpcURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ch := &chainEnv{t: t, ctx: ctx, c: c, abi: parsedABI}
	usdtAddr := ch.deploy(code, "Mock Tether USD", "USDT")
	usdcAddr := ch.deploy(code, "Mock USD Coin", "USDC")

	st, err := store.Open(ctx, testutil.Postgres(t, "stablepay_test_integration"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var tokens []store.Token
	for sym, addr := range map[string]string{"USDT": usdtAddr, "USDC": usdcAddr} {
		dec, err := c.Decimals(ctx, addr)
		if err != nil || dec != 6 {
			t.Fatalf("decimals of %s: %d %v", sym, dec, err)
		}
		tok := store.Token{ID: c.ID() + ":" + sym, Chain: c.ID(), Symbol: sym, Contract: addr, Decimals: dec}
		if err := st.Q().UpsertToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, tok)
	}

	// API
	deriver, err := hdwallet.NewEVM(testXpub)
	if err != nil {
		t.Fatal(err)
	}
	apiSrv := httptest.NewServer(api.New(st, deriver, tokens, api.Config{
		AdminToken: adminToken, PublicBaseURL: "http://checkout.test", DefaultExpiry: time.Hour, MaxExpiry: 24 * time.Hour,
	}, log).Handler())
	defer apiSrv.Close()

	recv := &receiver{}
	hookSrv := httptest.NewServer(recv)
	defer hookSrv.Close()

	post := func(path, token, body string) map[string]string {
		req, _ := http.NewRequest("POST", apiSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode >= 300 {
			t.Fatalf("POST %s: %d %v", path, resp.StatusCode, out)
		}
		s := map[string]string{}
		for k, v := range out {
			s[k] = fmt.Sprint(v)
		}
		return s
	}
	m := post("/v1/merchants", adminToken, fmt.Sprintf(`{"name":"Shop","webhook_url":%q}`, hookSrv.URL))
	recv.secret = []byte(m["webhook_secret"])
	apiKey := m["api_key"]

	// Watcher and dispatcher, ticked by hand for determinism.
	w, err := watcher.New(c, st, tokens, watcher.Config{
		Confirmations: confs, ReorgWindow: 32, BatchSize: 100, PollInterval: time.Millisecond, StartBlock: 0,
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	disp := webhook.NewDispatcher(st, log)
	syncAll := func() {
		t.Helper()
		for range 50 {
			done, err := w.Tick(ctx)
			if err != nil {
				t.Fatalf("tick: %v", err)
			}
			if done {
				break
			}
		}
		if _, err := disp.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id string) store.Invoice {
		inv, err := st.Q().Invoice(ctx, uuid.MustParse(id))
		if err != nil {
			t.Fatal(err)
		}
		return inv
	}
	syncAll()

	// ---- 1. Happy path: pay, detect, confirm, webhook, ledger ----
	inv1 := post("/v1/invoices", apiKey, `{"amount":"25000000","token":"USDT"}`)
	ch.pay(usdtAddr, inv1["deposit_address"], 25_000_000)
	syncAll()
	if s := status(inv1["id"]).Status; s != invoice.Detected {
		t.Fatalf("after payment: %s", s)
	}
	ch.mine(confs)
	syncAll()
	if s := status(inv1["id"]); s.Status != invoice.Confirmed || s.PaidOnTime.String() != "25000000" {
		t.Fatalf("after confirmations: %s %s", s.Status, s.PaidOnTime)
	}
	short := inv1["id"][:8]
	if got := fmt.Sprint(recv.got()); got != fmt.Sprintf("[%s:invoice.detected %s:invoice.confirmed]", short, short) {
		t.Fatalf("webhooks = %s", got)
	}

	// ---- 2. Reorg: a payment that is reorged out before it confirms ----
	inv2 := post("/v1/invoices", apiKey, `{"amount":"5000000","token":"USDC"}`)
	var snap string
	ch.rpc(&snap, "evm_snapshot")
	ch.pay(usdcAddr, inv2["deposit_address"], 5_000_000)
	syncAll()
	if s := status(inv2["id"]).Status; s != invoice.Detected {
		t.Fatalf("inv2 before reorg: %s", s)
	}
	var reverted bool
	ch.rpc(&reverted, "evm_revert", snap) // drops the blocks holding the payment
	ch.mine(confs + 2)                    // the chain continues on a different branch
	syncAll()
	if s := status(inv2["id"]).Status; s != invoice.Pending {
		t.Fatalf("inv2 after reorg: %s, want pending", s)
	}
	if got := recv.got(); got[len(got)-1] != inv2["id"][:8]+":invoice.reverted" {
		t.Fatalf("webhooks after reorg = %v", got)
	}

	// ---- 3. Wrong token sent to an invoice: ledgered, not counted ----
	ch.pay(usdtAddr, inv2["deposit_address"], 1_000)
	ch.mine(confs)
	syncAll()
	if s := status(inv2["id"]); s.Status != invoice.Pending || !s.PaidOnTime.IsZero() {
		t.Fatalf("inv2 after wrong token: %s %s", s.Status, s.PaidOnTime)
	}

	// ---- 4. Restart: a fresh watcher on the same DB changes nothing ----
	before := len(recv.got())
	w, _ = watcher.New(c, st, tokens, watcher.Config{Confirmations: confs, ReorgWindow: 32, BatchSize: 100, PollInterval: time.Millisecond, StartBlock: 0}, log)
	ch.mine(2)
	syncAll()
	if after := len(recv.got()); after != before {
		t.Fatalf("restart produced %d new webhooks", after-before)
	}

	// ---- 5. Reconciliation: ledger equals chain, difference 0 ----
	rep, err := reconcile.Run(ctx, c, st.Q(), tokens, confs)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	rep.Write(&sb)
	t.Log("\n" + sb.String())
	if !rep.OK() {
		t.Fatal("reconciliation mismatch")
	}
	nonEmpty := 0
	for _, r := range rep.Rows {
		if !r.OnChain.IsZero() {
			nonEmpty++
		}
	}
	if nonEmpty != 2 { // inv1 USDT, inv2 wrong-token USDT
		t.Fatalf("expected 2 funded address/token pairs, got %d", nonEmpty)
	}
	if recv.bad != 0 {
		t.Fatalf("%d webhooks failed signature verification", recv.bad)
	}
}
