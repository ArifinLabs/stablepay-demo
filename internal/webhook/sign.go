// Package webhook signs and delivers merchant notifications.
//
// Every request carries:
//
//	StablePay-Event-Id:   <uuid>      same on every retry; dedupe on it
//	StablePay-Event-Type: invoice.confirmed
//	StablePay-Signature:  t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<body>")>
//
// Signing the timestamp together with the body lets a receiver reject old
// requests replayed by an attacker, and the event ID lets it ignore
// legitimate retries it already processed.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderSignature = "StablePay-Signature"
	HeaderEventID   = "StablePay-Event-Id"
	HeaderEventType = "StablePay-Event-Type"

	// DefaultTolerance is how far a signature timestamp may be from the
	// receiver's clock.
	DefaultTolerance = 5 * time.Minute
)

var (
	ErrMalformed  = errors.New("webhook: malformed signature header")
	ErrMismatch   = errors.New("webhook: signature does not match")
	ErrStale      = errors.New("webhook: timestamp outside tolerance")
	ErrNoSecret   = errors.New("webhook: empty secret")
	errNoV1Values = fmt.Errorf("%w: no v1 signature", ErrMalformed)
)

func mac(secret []byte, ts int64, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(strconv.FormatInt(ts, 10)))
	m.Write([]byte("."))
	m.Write(body)
	return m.Sum(nil)
}

// Sign returns the StablePay-Signature header value for body at time ts.
func Sign(secret []byte, ts time.Time, body []byte) string {
	t := ts.Unix()
	return fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(mac(secret, t, body)))
}

// Verify checks a StablePay-Signature header against the raw request body.
// Pass the body exactly as received: re-encoding JSON changes the bytes.
// Several v1 values are accepted so a sender can rotate secrets.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	if len(secret) == 0 {
		return ErrNoSecret
	}
	var (
		ts    int64
		hasTS bool
		sigs  [][]byte
	)
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrMalformed
		}
		switch k {
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || hasTS {
				return ErrMalformed
			}
			ts, hasTS = n, true
		case "v1":
			b, err := hex.DecodeString(v)
			if err != nil {
				return ErrMalformed
			}
			sigs = append(sigs, b)
		}
		// Unknown schemes are ignored so new ones can be added later.
	}
	if !hasTS {
		return fmt.Errorf("%w: no timestamp", ErrMalformed)
	}
	if len(sigs) == 0 {
		return errNoV1Values
	}
	age := now.Sub(time.Unix(ts, 0))
	if age > tolerance || age < -tolerance {
		return ErrStale
	}
	want := mac(secret, ts, body)
	for _, s := range sigs {
		if hmac.Equal(s, want) { // constant time
			return nil
		}
	}
	return ErrMismatch
}
