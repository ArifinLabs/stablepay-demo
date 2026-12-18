// Package api is the merchant REST API and the public checkout endpoints.
//
//	POST /v1/merchants             admin token   create a merchant (returns API key + webhook secret once)
//	PUT  /v1/webhook               merchant key  set the webhook URL (returns a fresh secret)
//	POST /v1/invoices              merchant key  create an invoice (Idempotency-Key supported)
//	GET  /v1/invoices/{id}         merchant key  invoice status
//	GET  /v1/invoices/{id}/events  merchant key  events sent for the invoice
//	GET  /pay/{id}                 public        checkout page
//	GET  /pay/{id}/status          public        status for the checkout page
//	GET  /pay/{id}/qr.png          public        EIP-681 payment QR code
//	GET  /healthz                  public        liveness
package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skip2/go-qrcode"

	"github.com/arifintahu/stablepay-demo/internal/hdwallet"
	"github.com/arifintahu/stablepay-demo/internal/money"
	"github.com/arifintahu/stablepay-demo/internal/store"
	"github.com/arifintahu/stablepay-demo/internal/view"
	"github.com/arifintahu/stablepay-demo/web"
)

type Config struct {
	AdminToken    string
	PublicBaseURL string
	DefaultExpiry time.Duration
	MaxExpiry     time.Duration
}

type Server struct {
	st      *store.Store
	deriver hdwallet.Deriver
	tokens  map[string]store.Token // by symbol
	cfg     Config
	log     *slog.Logger
	now     func() time.Time
}

func New(st *store.Store, deriver hdwallet.Deriver, tokens []store.Token, cfg Config, log *slog.Logger) *Server {
	s := &Server{st: st, deriver: deriver, tokens: map[string]store.Token{}, cfg: cfg, log: log, now: time.Now}
	for _, t := range tokens {
		s.tokens[t.Symbol] = t
	}
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/merchants", s.admin(s.createMerchant))
	mux.HandleFunc("PUT /v1/webhook", s.merchant(s.setWebhook))
	mux.HandleFunc("POST /v1/invoices", s.merchant(s.createInvoice))
	mux.HandleFunc("GET /v1/invoices/{id}", s.merchant(s.getInvoice))
	mux.HandleFunc("GET /v1/invoices/{id}/events", s.merchant(s.invoiceEvents))

	checkout, _ := fs.Sub(web.Checkout, "checkout")
	page, _ := fs.ReadFile(checkout, "index.html")
	mux.HandleFunc("GET /pay/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		w.Write(page) //nolint:errcheck
	})
	mux.HandleFunc("GET /pay/{id}/status", s.publicStatus)
	mux.HandleFunc("GET /pay/{id}/qr.png", s.qr)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) }) //nolint:errcheck
	return s.logRequests(mux)
}

// ---- plumbing ----

type ctxMerchant struct{}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

func hashKey(k string) []byte {
	h := sha256.Sum256([]byte(k))
	return h[:]
}

func randomToken(prefix string) string {
	b := make([]byte, 32)
	rand.Read(b) //nolint:errcheck // crypto/rand never fails on supported platforms
	return prefix + hex.EncodeToString(b)
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.cfg.AdminToken)) != 1 {
			writeErr(w, http.StatusUnauthorized, "admin token required")
			return
		}
		h(w, r)
	}
}

func (s *Server) merchant(h func(http.ResponseWriter, *http.Request, store.Merchant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r)
		if key == "" {
			writeErr(w, http.StatusUnauthorized, "missing API key")
			return
		}
		m, err := s.st.Q().MerchantByAPIKeyHash(r.Context(), hashKey(key))
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		if err != nil {
			s.internal(w, err)
			return
		}
		h(w, r, m)
	}
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.log.Error("request failed", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) { r.code = code; r.ResponseWriter.WriteHeader(code) }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path != "/healthz" && !strings.HasSuffix(r.URL.Path, "/status") {
			s.log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code, "ms", time.Since(start).Milliseconds())
		}
	})
}

func validWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("webhook_url must be an absolute http(s) URL")
	}
	return nil
}

// ---- merchants ----

func (s *Server) createMerchant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name       string `json:"name"`
		WebhookURL string `json:"webhook_url"`
	}
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 200 {
		writeErr(w, http.StatusUnprocessableEntity, "name is required (max 200 characters)")
		return
	}
	if req.WebhookURL != "" {
		if err := validWebhookURL(req.WebhookURL); err != nil {
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}
	apiKey, secret := randomToken("sk_test_"), randomToken("whsec_")
	m, err := s.st.Q().CreateMerchant(r.Context(), req.Name, hashKey(apiKey), req.WebhookURL, secret)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": m.ID, "name": m.Name, "webhook_url": m.WebhookURL,
		"api_key":        apiKey, // shown once; only its hash is stored
		"webhook_secret": secret,
	})
}

func (s *Server) setWebhook(w http.ResponseWriter, r *http.Request, m store.Merchant) {
	var req struct {
		URL string `json:"url"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := validWebhookURL(req.URL); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	secret := randomToken("whsec_")
	if err := s.st.Q().SetWebhook(r.Context(), m.ID, req.URL, secret); err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhook_url": req.URL, "webhook_secret": secret})
}

// ---- invoices ----

type invoiceResponse struct {
	view.Invoice
	CheckoutURL string `json:"checkout_url"`
}

func (s *Server) respond(w http.ResponseWriter, code int, inv store.Invoice) {
	writeJSON(w, code, invoiceResponse{Invoice: view.FromStore(inv), CheckoutURL: s.cfg.PublicBaseURL + "/pay/" + inv.ID.String()})
}

func (s *Server) createInvoice(w http.ResponseWriter, r *http.Request, m store.Merchant) {
	var req struct {
		Amount           money.Amount `json:"amount"` // integer minor units, as a JSON string
		Token            string       `json:"token"`
		ExpiresInSeconds int64        `json:"expires_in_seconds"`
	}
	if !decode(w, r, &req) {
		return
	}
	tok, ok := s.tokens[strings.ToUpper(req.Token)]
	if !ok {
		writeErr(w, http.StatusUnprocessableEntity, fmt.Sprintf("token must be one of %s", s.symbols()))
		return
	}
	if req.Amount.IsZero() {
		writeErr(w, http.StatusUnprocessableEntity, `amount must be a positive integer in minor units, as a string (e.g. "2500000" for 2.5 USDC)`)
		return
	}
	expiry := s.cfg.DefaultExpiry
	if req.ExpiresInSeconds != 0 {
		expiry = time.Duration(req.ExpiresInSeconds) * time.Second
		if req.ExpiresInSeconds < 60 || expiry > s.cfg.MaxExpiry {
			writeErr(w, http.StatusUnprocessableEntity, fmt.Sprintf("expires_in_seconds must be between 60 and %d", int(s.cfg.MaxExpiry.Seconds())))
			return
		}
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 200 {
		writeErr(w, http.StatusBadRequest, "Idempotency-Key is too long (max 200)")
		return
	}

	ctx := r.Context()
	idx, err := s.st.Q().NextDerivationIndex(ctx)
	if err != nil {
		s.internal(w, err)
		return
	}
	addr, err := s.deriver.Address(uint32(idx))
	if err != nil {
		s.internal(w, err)
		return
	}
	inv, created, err := s.st.Q().CreateInvoice(ctx, store.Invoice{
		ID: uuid.New(), MerchantID: m.ID, Token: tok, Amount: req.Amount,
		DepositAddress: addr, DerivationIndex: idx, ExpiresAt: s.now().Add(expiry).UTC().Truncate(time.Second),
		IdempotencyKey: key,
	})
	if errors.Is(err, store.ErrIdempotencyConflict) {
		writeErr(w, http.StatusConflict, "Idempotency-Key was already used with a different amount or token")
		return
	}
	if err != nil {
		s.internal(w, err)
		return
	}
	code := http.StatusCreated
	if !created {
		code = http.StatusOK // replay of an earlier request
	} else {
		s.log.Info("invoice created", "invoice", inv.ID, "merchant", m.ID, "token", tok.Symbol, "amount", inv.Amount, "address", addr)
	}
	s.respond(w, code, inv)
}

func (s *Server) symbols() string {
	var out []string
	for sym := range s.tokens {
		out = append(out, sym)
	}
	return strings.Join(out, ", ")
}

// ownInvoice loads an invoice and hides other merchants' invoices as 404.
func (s *Server) ownInvoice(w http.ResponseWriter, r *http.Request, m store.Merchant) (store.Invoice, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "invoice not found")
		return store.Invoice{}, false
	}
	inv, err := s.st.Q().Invoice(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && inv.MerchantID != m.ID) {
		writeErr(w, http.StatusNotFound, "invoice not found")
		return store.Invoice{}, false
	}
	if err != nil {
		s.internal(w, err)
		return store.Invoice{}, false
	}
	return inv, true
}

func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request, m store.Merchant) {
	if inv, ok := s.ownInvoice(w, r, m); ok {
		s.respond(w, http.StatusOK, inv)
	}
}

func (s *Server) invoiceEvents(w http.ResponseWriter, r *http.Request, m store.Merchant) {
	inv, ok := s.ownInvoice(w, r, m)
	if !ok {
		return
	}
	evs, err := s.st.Q().InvoiceEvents(r.Context(), inv.ID)
	if err != nil {
		s.internal(w, err)
		return
	}
	out := make([]json.RawMessage, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Payload)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// ---- public checkout ----

func (s *Server) publicInvoice(w http.ResponseWriter, r *http.Request) (store.Invoice, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err == nil {
		inv, err := s.st.Q().Invoice(r.Context(), id)
		if err == nil {
			return inv, true
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.internal(w, err)
			return store.Invoice{}, false
		}
	}
	writeErr(w, http.StatusNotFound, "invoice not found")
	return store.Invoice{}, false
}

// PaymentURI is an EIP-681 token transfer request that wallets understand.
func PaymentURI(inv store.Invoice) string {
	chainID, ok := strings.CutPrefix(inv.Token.Chain, "evm:")
	if !ok {
		return ""
	}
	return fmt.Sprintf("ethereum:%s@%s/transfer?address=%s&uint256=%s", inv.Token.Contract, chainID, inv.DepositAddress, inv.Amount)
}

// publicStatus exposes only what the payer needs; no merchant data. The
// invoice ID is a random UUID, so it cannot be guessed.
func (s *Server) publicStatus(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.publicInvoice(w, r)
	if !ok {
		return
	}
	received := inv.PaidOnTime.Add(inv.PaidLate)
	chainID, _ := strconv.ParseUint(strings.TrimPrefix(inv.Token.Chain, "evm:"), 10, 64)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": inv.ID, "status": inv.Status, "token": inv.Token.Symbol, "token_contract": inv.Token.Contract,
		"chain_id": chainID, "decimals": inv.Token.Decimals,
		"amount": inv.Amount, "amount_display": inv.Amount.Format(inv.Token.Decimals),
		"received": received, "received_display": received.Format(inv.Token.Decimals),
		"deposit_address": inv.DepositAddress, "expires_at": inv.ExpiresAt.UTC(),
		"payment_uri": PaymentURI(inv), "server_time": s.now().UTC(),
	})
}

func (s *Server) qr(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.publicInvoice(w, r)
	if !ok {
		return
	}
	png, err := qrcode.Encode(PaymentURI(inv), qrcode.Medium, 320)
	if err != nil {
		s.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600") // the payment request never changes
	w.Write(png)                                            //nolint:errcheck
}
