// Package money holds token amounts as integer minor units.
//
// Stablecoin amounts never touch floating point anywhere in this service:
// the API takes them as decimal integer strings, Go holds them in big.Int,
// and Postgres stores them as NUMERIC(78,0) (wide enough for any uint256).
package money

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// maxUint256 is the largest value an ERC-20 Transfer can carry.
var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// Amount is a non-negative integer number of token minor units
// (for a 6-decimal token, 1 USDC = 1_000_000). The zero value is 0.
// Amount is immutable: every operation returns a new value.
type Amount struct {
	v *big.Int
}

var (
	ErrInvalid  = errors.New("money: amount must be a non-negative integer string")
	ErrTooLarge = errors.New("money: amount exceeds uint256")
)

// Zero is the zero amount.
var Zero = Amount{}

// Parse reads a canonical decimal integer: digits only, no sign, no
// whitespace, no leading zeros (except "0" itself), no decimal point.
// Being strict here means one value has exactly one spelling.
func Parse(s string) (Amount, error) {
	if s == "" {
		return Amount{}, ErrInvalid
	}
	if len(s) > 78 { // uint256 max has 78 digits
		return Amount{}, ErrTooLarge
	}
	if len(s) > 1 && s[0] == '0' {
		return Amount{}, ErrInvalid
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return Amount{}, ErrInvalid
		}
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Amount{}, ErrInvalid
	}
	return FromBig(v)
}

// MustParse is Parse for constants in tests and examples. It panics on error.
func MustParse(s string) Amount {
	a, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return a
}

// FromBig copies v into an Amount. It rejects negatives and values above uint256.
func FromBig(v *big.Int) (Amount, error) {
	if v == nil {
		return Amount{}, nil
	}
	if v.Sign() < 0 {
		return Amount{}, ErrInvalid
	}
	if v.Cmp(maxUint256) > 0 {
		return Amount{}, ErrTooLarge
	}
	return Amount{v: new(big.Int).Set(v)}, nil
}

// FromUint64 builds an Amount from a small constant.
func FromUint64(n uint64) Amount { return Amount{v: new(big.Int).SetUint64(n)} }

func (a Amount) big() *big.Int {
	if a.v == nil {
		return new(big.Int)
	}
	return a.v
}

// Big returns a copy of the value as a big.Int.
func (a Amount) Big() *big.Int { return new(big.Int).Set(a.big()) }

// Add returns a+b. The sum of two uint256 values fits easily in big.Int;
// callers that need the result to stay on-chain sized can check IsUint256.
func (a Amount) Add(b Amount) Amount { return Amount{v: new(big.Int).Add(a.big(), b.big())} }

// Sub returns a-b, or an error if the result would be negative.
func (a Amount) Sub(b Amount) (Amount, error) {
	r := new(big.Int).Sub(a.big(), b.big())
	if r.Sign() < 0 {
		return Amount{}, fmt.Errorf("money: %s - %s is negative", a, b)
	}
	return Amount{v: r}, nil
}

// Cmp returns -1, 0 or +1.
func (a Amount) Cmp(b Amount) int { return a.big().Cmp(b.big()) }

// IsZero reports whether a == 0.
func (a Amount) IsZero() bool { return a.big().Sign() == 0 }

// String returns the canonical decimal integer form, e.g. "2500000".
func (a Amount) String() string { return a.big().String() }

// Format renders the amount in whole tokens, e.g. Format(6) of 2500000 is
// "2.500000". It is for display only; it never goes back into arithmetic.
func (a Amount) Format(decimals int) string {
	s := a.big().String()
	if decimals <= 0 {
		return s
	}
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals-len(s)+1) + s
	}
	return s[:len(s)-decimals] + "." + s[len(s)-decimals:]
}

// MarshalJSON writes the amount as a JSON string so no client parses it
// into a float64 and silently loses precision.
func (a Amount) MarshalJSON() ([]byte, error) { return json.Marshal(a.String()) }

// UnmarshalJSON accepts only a JSON string holding a canonical integer.
func (a *Amount) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%w (send it as a JSON string, e.g. \"2500000\")", ErrInvalid)
	}
	v, err := Parse(s)
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// Value implements driver.Valuer; Postgres casts the text to NUMERIC.
func (a Amount) Value() (driver.Value, error) { return a.String(), nil }

// Scan implements sql.Scanner for NUMERIC columns.
func (a *Amount) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	case int64:
		s = fmt.Sprint(v)
	case nil:
		*a = Amount{}
		return nil
	default:
		return fmt.Errorf("money: cannot scan %T", src)
	}
	v, err := Parse(s)
	if err != nil {
		return fmt.Errorf("money: scan %q: %w", s, err)
	}
	*a = v
	return nil
}
