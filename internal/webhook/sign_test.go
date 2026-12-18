package webhook

import (
	"errors"
	"testing"
	"time"
)

var (
	secret = []byte("whsec_test_only_0123456789abcdef0123456789abcdef")
	body   = []byte(`{"id":"evt_1","type":"invoice.confirmed"}`)
	now    = time.Unix(1_767_225_600, 0)
)

func TestSignVerifyRoundTrip(t *testing.T) {
	h := Sign(secret, now, body)
	if err := Verify(secret, h, body, now, DefaultTolerance); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// A fixed vector, so a receiver written in another language can check its
// implementation against ours. Computed independently with:
//
//	printf '1767225600.{"id":"evt_1","type":"invoice.confirmed"}' |
//	  openssl dgst -sha256 -hmac 'whsec_test_only_0123456789abcdef0123456789abcdef'
func TestKnownVector(t *testing.T) {
	want := "t=1767225600,v1=" + knownMAC
	if got := Sign(secret, now, body); got != want {
		t.Fatalf("Sign = %s\nwant   %s", got, want)
	}
}

func TestVerifyFailures(t *testing.T) {
	good := Sign(secret, now, body)
	tests := []struct {
		name   string
		secret []byte
		header string
		body   []byte
		now    time.Time
		want   error
	}{
		{"tampered body", secret, good, []byte(`{"id":"evt_1","type":"invoice.overpaid"}`), now, ErrMismatch},
		{"wrong secret", []byte("other"), good, body, now, ErrMismatch},
		{"empty secret", nil, good, body, now, ErrNoSecret},
		{"too old", secret, good, body, now.Add(6 * time.Minute), ErrStale},
		{"from the future", secret, good, body, now.Add(-6 * time.Minute), ErrStale},
		{"no timestamp", secret, "v1=00", body, now, ErrMalformed},
		{"no v1", secret, "t=1767225600", body, now, ErrMalformed},
		{"bad hex", secret, "t=1767225600,v1=zz", body, now, ErrMalformed},
		{"garbage", secret, "hello", body, now, ErrMalformed},
		{"duplicate t", secret, "t=1,t=2,v1=00", body, now, ErrMalformed},
		{"timestamp swapped, old signature", secret, "t=1767225660," + good[len("t=1767225600,"):], body, now, ErrMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.secret, tt.header, tt.body, tt.now, DefaultTolerance)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestVerifyAcceptsAnyOfSeveralSignatures(t *testing.T) {
	good := Sign(secret, now, body)
	rotated := good + ",v1=" + "00112233"
	if err := Verify(secret, rotated, body, now, DefaultTolerance); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	unknownScheme := good + ",v9=abc"
	if err := Verify(secret, unknownScheme, body, now, DefaultTolerance); err != nil {
		t.Fatalf("unknown scheme should be ignored: %v", err)
	}
}

const knownMAC = "0756dd9a1093e0f3d7cb9713211940796b8dfa14863a198a9de89d9a14059cf6"
