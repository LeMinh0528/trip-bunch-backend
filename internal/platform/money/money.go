// Package money holds the shared money primitives (Data Contracts §1.2, §5.4.2; BACKEND §6):
// integer minor units, exact conversion with math/big.Rat, half-even rounding and
// largest-remainder allocation. No float anywhere in this package (CODING_RULES §8.4).
package money

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
)

// Money is an amount in the currency's minor unit (VND 0 decimals, USD 2…).
type Money struct {
	Amount   int64
	Currency string
}

// Exponent returns the ISO 4217 minor-unit exponent of currency.
// The Android (:core:money) and iOS (Money) tables must stay identical to this one.
func Exponent(currency string) (int, bool) {
	e, ok := exponents[currency]
	return e, ok
}

// ParseDecimal parses the API decimal format ^\d+(\.\d+)?$ (openapi Decimal) exactly.
// big.Rat.SetString alone would also accept "1/3", "1e9" or "-1", so the format is checked first.
func ParseDecimal(s string) (*big.Rat, bool) {
	digits, dots := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c == '.' && i > 0 && i < len(s)-1 && dots == 0:
			dots++
		default:
			return nil, false
		}
	}
	if digits == 0 {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// ParseRate parses an fx rate: a Decimal > 0 that fits numeric(18,8) — ≤ 10 integer digits, ≤ 8 decimals.
func ParseRate(s string) (*big.Rat, bool) {
	intDigits, decimals := len(s), 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intDigits, decimals = i, len(s)-i-1
	}
	if intDigits > 10 || decimals > 8 {
		return nil, false
	}
	r, ok := ParseDecimal(s)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

// RoundHalfEven rounds r to the nearest integer, ties to the even neighbour (banker's rounding).
func RoundHalfEven(r *big.Rat) *big.Int {
	num, den := r.Num(), r.Denom() // den > 0; never modify these, they alias r
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	twiceRem := new(big.Int).Abs(rem)
	twiceRem.Lsh(twiceRem, 1)
	cmp := twiceRem.Cmp(den)
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) { // parity of a negative big.Int matches its absolute value
		if num.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	return q
}

// Convert returns round_half_even(amount × rate × 10^(exp_base − exp_cur)) in base (Data Contracts §5.4.2).
// rate is "1 unit of m.Currency = rate units of base".
func Convert(m Money, base string, rate *big.Rat) (Money, error) {
	ec, ok := Exponent(m.Currency)
	if !ok {
		return Money{}, fmt.Errorf("unknown currency %q", m.Currency)
	}
	eb, ok := Exponent(base)
	if !ok {
		return Money{}, fmt.Errorf("unknown currency %q", base)
	}
	if rate == nil || rate.Sign() <= 0 {
		return Money{}, errors.New("fx rate must be > 0")
	}
	r := new(big.Rat).SetInt64(m.Amount)
	r.Mul(r, rate)
	diff := eb - ec
	if diff < 0 {
		diff = -diff
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(diff)), nil))
	if eb >= ec {
		r.Mul(r, scale)
	} else {
		r.Quo(r, scale)
	}
	q := RoundHalfEven(r)
	if !q.IsInt64() {
		return Money{}, errors.New("converted amount overflows int64")
	}
	return Money{Amount: q.Int64(), Currency: base}, nil
}

// Allocate splits total (≥ 0) into len(weights) integer parts proportional to weights (each ≥ 0,
// sum > 0) with the largest-remainder method: every part gets ⌊raw⌋, then the leftover units go
// one by one to the largest fractional parts. Ties go to the lower index, so callers must pass
// weights sorted by member_id ascending (Data Contracts §1.2, §5.4.1).
func Allocate(total int64, weights []*big.Rat) ([]int64, error) {
	if total < 0 {
		return nil, errors.New("allocate: total must be >= 0")
	}
	sum := new(big.Rat)
	for _, w := range weights {
		if w.Sign() < 0 {
			return nil, errors.New("allocate: weights must be >= 0")
		}
		sum.Add(sum, w)
	}
	if sum.Sign() == 0 {
		return nil, errors.New("allocate: weights must sum to > 0")
	}

	parts := make([]int64, len(weights))
	fracs := make([]*big.Rat, len(weights))
	t := new(big.Rat).SetInt64(total)
	left := total
	for i, w := range weights {
		raw := new(big.Rat).Mul(t, w)
		raw.Quo(raw, sum)
		floor := new(big.Int).Quo(raw.Num(), raw.Denom()) // raw ≥ 0, so truncation is floor
		parts[i] = floor.Int64()                          // ≤ total, fits
		fracs[i] = raw.Sub(raw, new(big.Rat).SetInt(floor))
		left -= parts[i]
	}

	order := make([]int, len(weights))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return fracs[b].Cmp(fracs[a]) })
	for k := int64(0); k < left; k++ { // left < len(weights): every fraction is < 1
		parts[order[k]]++
	}
	return parts, nil
}

// ISO 4217 active currencies. Anything not listed is rejected rather than guessed.
var exponents = func() map[string]int {
	m := map[string]int{}
	for exp, codes := range map[int][]string{
		0: {"BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF"},
		2: {"AED", "AFN", "ALL", "AMD", "ANG", "AOA", "ARS", "AUD", "AWG", "AZN", "BAM", "BBD", "BDT", "BGN", "BMD", "BND",
			"BOB", "BOV", "BRL", "BSD", "BTN", "BWP", "BYN", "BZD", "CAD", "CDF", "CHE", "CHF", "CHW", "CNY", "COP", "COU",
			"CRC", "CUP", "CVE", "CZK", "DKK", "DOP", "DZD", "EGP", "ERN", "ETB", "EUR", "FJD", "FKP", "GBP", "GEL", "GHS",
			"GIP", "GMD", "GTQ", "GYD", "HKD", "HNL", "HTG", "HUF", "IDR", "ILS", "INR", "IRR", "JMD", "KES", "KGS", "KHR",
			"KPW", "KYD", "KZT", "LAK", "LBP", "LKR", "LRD", "LSL", "MAD", "MDL", "MGA", "MKD", "MMK", "MNT", "MOP", "MRU",
			"MUR", "MVR", "MWK", "MXN", "MXV", "MYR", "MZN", "NAD", "NGN", "NIO", "NOK", "NPR", "NZD", "PAB", "PEN", "PGK",
			"PHP", "PKR", "PLN", "QAR", "RON", "RSD", "RUB", "SAR", "SBD", "SCR", "SDG", "SEK", "SGD", "SHP", "SLE", "SOS",
			"SRD", "SSP", "STN", "SVC", "SYP", "SZL", "THB", "TJS", "TMT", "TOP", "TRY", "TTD", "TWD", "TZS", "UAH", "USD",
			"USN", "UYU", "UZS", "VED", "VES", "WST", "XCD", "XCG", "YER", "ZAR", "ZMW", "ZWG"},
		3: {"BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND"},
		4: {"CLF", "UYW"},
	} {
		for _, c := range codes {
			m[c] = exp
		}
	}
	return m
}()
