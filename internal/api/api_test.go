package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arifintahu/stablepay-demo/internal/hdwallet"
	"github.com/arifintahu/stablepay-demo/internal/store"
	"github.com/arifintahu/stablepay-demo/internal/testutil"
)

const admin = "test-admin-token-0123456789"

var usdc = store.Token{ID: "evm:31337:USDC", Chain: "evm:31337", Symbol: "USDC", Contract: "0x5FbDB2315678afecb367f032d93F642f64180aa3", Decimals: 6}

func server(t *testing.T) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testutil.Postgres(t, "stablepay_test_api"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Q().UpsertToken(ctx, usdc); err != nil {
		t.Fatal(err)
	}
	xpub, _ := hdwallet.AccountXpubFromMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "")
	d, err := hdwallet.NewEVM(xpub)
	if err != nil {
		t.Fatal(err)
	}
	s := New(st, d, []store.Token{usdc}, Config{AdminToken: admin, PublicBaseURL: "http://pay.test", DefaultExpiry: 30 * time.Minute, MaxExpiry: 24 * time.Hour},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, method, path, token, body string, hdr ...string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func merchantKey(t *testing.T, srv *httptest.Server) string {
	code, m := call(t, srv, "POST", "/v1/merchants", admin, `{"name":"Acme","webhook_url":"http://localhost:9000/webhooks/stablepay"}`)
	if code != 201 || !strings.HasPrefix(m["api_key"].(string), "sk_test_") || !strings.HasPrefix(m["webhook_secret"].(string), "whsec_") {
		t.Fatalf("create merchant: %d %v", code, m)
	}
	return m["api_key"].(string)
}

func TestAuth(t *testing.T) {
	srv := server(t)
	if code, _ := call(t, srv, "POST", "/v1/merchants", "wrong", `{"name":"x"}`); code != 401 {
		t.Errorf("bad admin token: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/v1/invoices", "", `{}`); code != 401 {
		t.Errorf("no key: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/v1/invoices", "sk_test_nope", `{}`); code != 401 {
		t.Errorf("unknown key: %d", code)
	}
}

func TestCreateAndGetInvoice(t *testing.T) {
	srv := server(t)
	key := merchantKey(t, srv)

	code, inv := call(t, srv, "POST", "/v1/invoices", key, `{"amount":"2500000","token":"usdc","expires_in_seconds":600}`, "Idempotency-Key", "order-42")
	if code != 201 {
		t.Fatalf("create: %d %v", code, inv)
	}
	// Index 0 of the BIP-39 test mnemonic.
	if inv["deposit_address"] != "0x9858EfFD232B4033E47d90003D41EC34EcaEda94" || inv["status"] != "pending" ||
		inv["amount"] != "2500000" || inv["amount_display"] != "2.500000" || inv["received"] != "0" {
		t.Fatalf("invoice = %v", inv)
	}
	if !strings.HasPrefix(inv["checkout_url"].(string), "http://pay.test/pay/") {
		t.Fatalf("checkout_url = %v", inv["checkout_url"])
	}

	// Same key, same body: the original invoice, not a new address.
	code, again := call(t, srv, "POST", "/v1/invoices", key, `{"amount":"2500000","token":"USDC","expires_in_seconds":600}`, "Idempotency-Key", "order-42")
	if code != 200 || again["id"] != inv["id"] {
		t.Fatalf("replay: %d %v", code, again)
	}
	code, _ = call(t, srv, "POST", "/v1/invoices", key, `{"amount":"1","token":"USDC"}`, "Idempotency-Key", "order-42")
	if code != 409 {
		t.Fatalf("conflicting replay: %d", code)
	}

	// A second invoice gets a fresh address.
	_, second := call(t, srv, "POST", "/v1/invoices", key, `{"amount":"1","token":"USDC"}`)
	if second["deposit_address"] == inv["deposit_address"] {
		t.Fatal("address reused")
	}

	id := inv["id"].(string)
	if code, got := call(t, srv, "GET", "/v1/invoices/"+id, key, ""); code != 200 || got["id"] != id {
		t.Fatalf("get: %d %v", code, got)
	}
	other := merchantKey(t, srv)
	if code, _ := call(t, srv, "GET", "/v1/invoices/"+id, other, ""); code != 404 {
		t.Fatalf("other merchant can read invoice: %d", code)
	}
	if code, got := call(t, srv, "GET", "/v1/invoices/"+id+"/events", key, ""); code != 200 || len(got["events"].([]any)) != 0 {
		t.Fatalf("events: %d %v", code, got)
	}
}

func TestInvoiceValidation(t *testing.T) {
	srv := server(t)
	key := merchantKey(t, srv)
	for name, body := range map[string]string{
		"float amount":     `{"amount":2.5,"token":"USDC"}`,
		"number amount":    `{"amount":2500000,"token":"USDC"}`,
		"decimal string":   `{"amount":"2.5","token":"USDC"}`,
		"negative":         `{"amount":"-1","token":"USDC"}`,
		"unknown field":    `{"amount":"1","token":"USDC","currency":"USD"}`,
		"zero":             `{"amount":"0","token":"USDC"}`,
		"unknown token":    `{"amount":"1","token":"DAI"}`,
		"expiry too short": `{"amount":"1","token":"USDC","expires_in_seconds":5}`,
		"expiry too long":  `{"amount":"1","token":"USDC","expires_in_seconds":999999}`,
	} {
		if code, resp := call(t, srv, "POST", "/v1/invoices", key, body); code != 400 && code != 422 {
			t.Errorf("%s: %d %v", name, code, resp)
		}
	}
	if code, _ := call(t, srv, "PUT", "/v1/webhook", key, `{"url":"ftp://x"}`); code != 422 {
		t.Errorf("bad webhook url accepted: %d", code)
	}
	if code, r := call(t, srv, "PUT", "/v1/webhook", key, `{"url":"https://shop.example/hook"}`); code != 200 || r["webhook_secret"] == "" {
		t.Errorf("set webhook: %d %v", code, r)
	}
}

func TestPublicCheckout(t *testing.T) {
	srv := server(t)
	key := merchantKey(t, srv)
	_, inv := call(t, srv, "POST", "/v1/invoices", key, `{"amount":"2500000","token":"USDC"}`)
	id := inv["id"].(string)

	code, st := call(t, srv, "GET", "/pay/"+id+"/status", "", "")
	want := "ethereum:" + usdc.Contract + "@31337/transfer?address=0x9858EfFD232B4033E47d90003D41EC34EcaEda94&uint256=2500000"
	if code != 200 || st["payment_uri"] != want || st["chain_id"] != float64(31337) {
		t.Fatalf("status: %d %v", code, st)
	}
	if _, leaked := st["merchant_id"]; leaked {
		t.Fatal("public status leaks merchant data")
	}

	resp, err := http.Get(srv.URL + "/pay/" + id + "/qr.png")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(b, []byte("\x89PNG")) {
		t.Fatal("qr is not a PNG")
	}

	resp, _ = http.Get(srv.URL + "/pay/" + id)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "Amount due") {
		t.Fatalf("checkout page: %d", resp.StatusCode)
	}

	if code, _ := call(t, srv, "GET", "/pay/not-a-uuid/status", "", ""); code != 404 {
		t.Fatalf("bad id: %d", code)
	}
}
