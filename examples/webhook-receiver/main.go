// Command webhook-receiver is the smallest correct merchant endpoint.
//
// It deliberately does not import anything from this repository: it shows
// what a merchant writes in their own codebase, in any language.
//
//  1. Read the raw body (do not decode and re-encode it before verifying).
//  2. Check the timestamp is recent and the HMAC matches, in constant time.
//  3. Dedupe on the event ID: retries carry the same ID.
//  4. Answer 2xx quickly; do slow work asynchronously.
//
// Run: WEBHOOK_SECRET=whsec_... go run ./examples/webhook-receiver
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const tolerance = 5 * time.Minute

func verify(secret []byte, header string, body []byte, now time.Time) bool {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(t, 0)); d > tolerance || d < -tolerance {
		return false // stale or from the future: possible replay
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts + "."))
	m.Write(body)
	want := m.Sum(nil)
	for _, s := range sigs {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

func main() {
	secret := []byte(os.Getenv("WEBHOOK_SECRET"))
	if len(secret) == 0 {
		log.Fatal("set WEBHOOK_SECRET")
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":9000"
	}

	var mu sync.Mutex
	seen := map[string]bool{} // use a table with a unique key in production

	http.HandleFunc("POST /webhooks/stablepay", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if !verify(secret, r.Header.Get("StablePay-Signature"), body, time.Now()) {
			log.Printf("rejected: bad signature")
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		id := r.Header.Get("StablePay-Event-Id")
		mu.Lock()
		dup := seen[id]
		seen[id] = true
		mu.Unlock()
		if dup {
			log.Printf("duplicate event %s ignored", id)
			w.WriteHeader(http.StatusOK) // still 2xx, so the sender stops retrying
			return
		}

		var ev struct {
			Type string `json:"type"`
			Data struct {
				ID       string `json:"id"`
				Status   string `json:"status"`
				Amount   string `json:"amount"`
				Received string `json:"received"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		log.Printf("event %s %s: invoice %s is %s (amount %s, received %s)",
			id, ev.Type, ev.Data.ID, ev.Data.Status, ev.Data.Amount, ev.Data.Received)
		if ev.Type == "invoice.confirmed" || ev.Type == "invoice.overpaid" {
			log.Printf("-> fulfil order for invoice %s", ev.Data.ID)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	log.Printf("webhook receiver listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
