package money

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"
)

func TestParse(t *testing.T) {
	maxU256 := "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	tests := []struct {
		in      string
		want    string
		wantErr error
	}{
		{"0", "0", nil},
		{"1", "1", nil},
		{"2500000", "2500000", nil},
		{maxU256, maxU256, nil},
		{"115792089237316195423570985008687907853269984665640564039457584007913129639936", "", ErrTooLarge},
		{"1" + maxU256, "", ErrTooLarge},
		{"", "", ErrInvalid},
		{"-1", "", ErrInvalid},
		{"+1", "", ErrInvalid},
		{"01", "", ErrInvalid},
		{"1.5", "", ErrInvalid},
		{"1e6", "", ErrInvalid},
		{" 1", "", ErrInvalid},
		{"0x10", "", ErrInvalid},
		{"١", "", ErrInvalid}, // non-ASCII digit
	}
	for _, tt := range tests {
		got, err := Parse(tt.in)
		if !errors.Is(err, tt.wantErr) {
			t.Errorf("Parse(%q) err = %v, want %v", tt.in, err, tt.wantErr)
			continue
		}
		if err == nil && got.String() != tt.want {
			t.Errorf("Parse(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestFromBigRejectsNegative(t *testing.T) {
	if _, err := FromBig(big.NewInt(-1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestArithmetic(t *testing.T) {
	a, b := MustParse("2500000"), MustParse("1000000")
	if got := a.Add(b).String(); got != "3500000" {
		t.Errorf("Add = %s", got)
	}
	d, err := a.Sub(b)
	if err != nil || d.String() != "1500000" {
		t.Errorf("Sub = %s, %v", d, err)
	}
	if _, err := b.Sub(a); err == nil {
		t.Error("Sub into negative: want error")
	}
	if a.Cmp(b) != 1 || b.Cmp(a) != -1 || a.Cmp(MustParse("2500000")) != 0 {
		t.Error("Cmp wrong")
	}
	if !Zero.IsZero() || a.IsZero() {
		t.Error("IsZero wrong")
	}
	// Operations must not mutate their inputs.
	_ = a.Add(b)
	if a.String() != "2500000" {
		t.Error("Add mutated receiver")
	}
	// The source big.Int is copied, so changing it later changes nothing.
	src := big.NewInt(7)
	c, _ := FromBig(src)
	src.SetInt64(9)
	if c.String() != "7" {
		t.Error("FromBig aliased its input")
	}
}

func TestFormat(t *testing.T) {
	tests := []struct {
		in   string
		dec  int
		want string
	}{
		{"2500000", 6, "2.500000"},
		{"1", 6, "0.000001"},
		{"0", 6, "0.000000"},
		{"1000000", 6, "1.000000"},
		{"123", 0, "123"},
		{"1234567", 2, "12345.67"},
	}
	for _, tt := range tests {
		if got := MustParse(tt.in).Format(tt.dec); got != tt.want {
			t.Errorf("Format(%s, %d) = %s, want %s", tt.in, tt.dec, got, tt.want)
		}
	}
}

func TestJSON(t *testing.T) {
	b, err := json.Marshal(struct{ A Amount }{MustParse("2500000")})
	if err != nil || string(b) != `{"A":"2500000"}` {
		t.Fatalf("marshal = %s, %v", b, err)
	}
	var v struct{ A Amount }
	if err := json.Unmarshal([]byte(`{"A":"42"}`), &v); err != nil || v.A.String() != "42" {
		t.Fatalf("unmarshal = %s, %v", v.A, err)
	}
	// A JSON number is refused: it would have gone through float64 in many clients.
	if err := json.Unmarshal([]byte(`{"A":2500000}`), &v); err == nil {
		t.Fatal("JSON number accepted, want error")
	}
	if err := json.Unmarshal([]byte(`{"A":"2.5"}`), &v); err == nil {
		t.Fatal("decimal string accepted, want error")
	}
}

func TestScan(t *testing.T) {
	var a Amount
	for _, src := range []any{"2500000", []byte("2500000"), int64(2500000)} {
		if err := a.Scan(src); err != nil || a.String() != "2500000" {
			t.Errorf("Scan(%T) = %s, %v", src, a, err)
		}
	}
	if err := a.Scan(1.5); err == nil {
		t.Error("Scan(float64) accepted")
	}
}
