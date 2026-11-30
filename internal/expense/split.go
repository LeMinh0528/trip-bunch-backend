package expense

import (
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/money"
)

// Split methods (openapi SplitMethod).
const (
	SplitEqual   = "equal"
	SplitExact   = "exact"
	SplitPercent = "percent"
	SplitShares  = "shares"
)

type PayerInput struct {
	MemberID string `json:"member_id"`
	Amount   int64  `json:"amount"`
}

// SplitInput.InputValue is empty for equal, minor units for exact, a percent (≤ 2 decimals)
// for percent, a share (step 0.5) for shares (openapi SplitInput).
type SplitInput struct {
	MemberID   string `json:"member_id"`
	InputValue string `json:"input_value,omitempty"`
}

// SplitRequest is openapi SplitPreviewRequest and the "input" of testdata/vectors/split.
type SplitRequest struct {
	Amount       int64        `json:"amount"`
	Currency     string       `json:"currency"`
	BaseCurrency string       `json:"base_currency"`
	FxRate       string       `json:"fx_rate"`
	Payers       []PayerInput `json:"payers"`
	SplitMethod  string       `json:"split_method"`
	Splits       []SplitInput `json:"splits"`
}

type Payer struct {
	MemberID   string `json:"member_id"`
	Amount     int64  `json:"amount"`
	AmountBase int64  `json:"amount_base"`
}

type Split struct {
	MemberID   string `json:"member_id"`
	Amount     int64  `json:"amount"`
	AmountBase int64  `json:"amount_base"`
}

// SplitResult is openapi SplitPreview and the "expected" of testdata/vectors/split.
type SplitResult struct {
	AmountBase int64   `json:"amount_base"`
	Payers     []Payer `json:"payers"`
	Splits     []Split `json:"splits"`
}

// ComputeSplit is the pure split algorithm of Data Contracts §5.4.1–5.4.2: splits in the expense
// currency, conversion to base with half-even rounding, then payers and splits each get their
// share of amount_base by largest remainder. Member ids are compared as strings (canonical
// lowercase UUIDs sort the same as their bytes); payers and splits come back sorted by member_id.
func ComputeSplit(req SplitRequest) (SplitResult, error) {
	fields := map[string]string{}
	if req.Amount < 1 {
		fields["amount"] = "must be >= 1"
	}
	if _, ok := money.Exponent(req.Currency); !ok {
		fields["currency"] = "unknown ISO 4217 currency"
	}
	if _, ok := money.Exponent(req.BaseCurrency); !ok {
		fields["base_currency"] = "unknown ISO 4217 currency"
	}
	rate := big.NewRat(1, 1)
	if req.FxRate != "" || req.Currency != req.BaseCurrency {
		r, ok := money.ParseRate(req.FxRate)
		if !ok {
			fields["fx_rate"] = "must be a decimal > 0 with at most 8 decimal places"
		} else {
			rate = r
		}
	}
	if len(req.Payers) == 0 {
		fields["payers"] = "at least one payer"
	}
	if len(req.Splits) == 0 {
		fields["splits"] = "at least one participant"
	}
	checkMembers(fields, "payers", len(req.Payers), func(i int) string { return req.Payers[i].MemberID })
	checkMembers(fields, "splits", len(req.Splits), func(i int) string { return req.Splits[i].MemberID })
	if len(fields) > 0 {
		return SplitResult{}, apperr.Validation(fields)
	}

	payers := slices.Clone(req.Payers)
	slices.SortFunc(payers, func(a, b PayerInput) int { return strings.Compare(a.MemberID, b.MemberID) })
	splits := slices.Clone(req.Splits)
	slices.SortFunc(splits, func(a, b SplitInput) int { return strings.Compare(a.MemberID, b.MemberID) })

	var paid int64
	for i, p := range payers {
		if p.Amount < 1 {
			return SplitResult{}, apperr.Validation(map[string]string{fmt.Sprintf("payers[%d].amount", i): "must be >= 1"})
		}
		if p.Amount > req.Amount-paid { // also keeps the running sum from overflowing
			return SplitResult{}, sumMismatch("payers", req.Amount)
		}
		paid += p.Amount
	}
	if paid != req.Amount {
		return SplitResult{}, sumMismatch("payers", req.Amount)
	}

	amounts, err := splitAmounts(req.Amount, req.SplitMethod, splits)
	if err != nil {
		return SplitResult{}, err
	}

	base, err := money.Convert(money.Money{Amount: req.Amount, Currency: req.Currency}, req.BaseCurrency, rate)
	if err != nil {
		return SplitResult{}, apperr.Validation(map[string]string{"amount": err.Error()})
	}

	payerWeights := make([]*big.Rat, len(payers))
	for i, p := range payers {
		payerWeights[i] = new(big.Rat).SetInt64(p.Amount)
	}
	payersBase, err := money.Allocate(base.Amount, payerWeights)
	if err != nil {
		return SplitResult{}, fmt.Errorf("allocate payers: %w", err)
	}
	splitWeights := make([]*big.Rat, len(amounts))
	for i, a := range amounts {
		splitWeights[i] = new(big.Rat).SetInt64(a)
	}
	splitsBase, err := money.Allocate(base.Amount, splitWeights)
	if err != nil {
		return SplitResult{}, fmt.Errorf("allocate splits: %w", err)
	}

	res := SplitResult{AmountBase: base.Amount, Payers: make([]Payer, len(payers)), Splits: make([]Split, len(splits))}
	for i, p := range payers {
		res.Payers[i] = Payer{MemberID: p.MemberID, Amount: p.Amount, AmountBase: payersBase[i]}
	}
	for i, s := range splits {
		res.Splits[i] = Split{MemberID: s.MemberID, Amount: amounts[i], AmountBase: splitsBase[i]}
	}
	return res, nil
}

// splitAmounts implements the method table of Data Contracts §5.4.1 on splits sorted by member_id.
func splitAmounts(total int64, method string, splits []SplitInput) ([]int64, error) {
	n := int64(len(splits))
	out := make([]int64, n)
	field := func(i int) string { return fmt.Sprintf("splits[%d].input_value", i) }

	switch method {
	case SplitEqual:
		q, r := total/n, total%n
		for i := range out {
			out[i] = q
			if int64(i) < r {
				out[i]++
			}
		}
		return out, nil

	case SplitExact:
		var sum int64
		for i, s := range splits {
			v, ok := parseMinor(s.InputValue)
			if !ok {
				return nil, apperr.Validation(map[string]string{field(i): "must be a whole amount in minor units >= 0"})
			}
			if v > total-sum {
				return nil, sumMismatch("splits", total)
			}
			out[i] = v
			sum += v
		}
		if sum != total {
			return nil, sumMismatch("splits", total)
		}
		return out, nil

	case SplitPercent, SplitShares:
		// percent: ≤ 2 decimals and Σ = 100; shares: step 0.5 and Σ > 0.
		step, wantSum := big.NewRat(100, 1), big.NewRat(100, 1)
		if method == SplitShares {
			step, wantSum = big.NewRat(2, 1), nil
		}
		weights := make([]*big.Rat, n)
		sum := new(big.Rat)
		for i, s := range splits {
			w, ok := money.ParseDecimal(s.InputValue)
			if !ok || !new(big.Rat).Mul(w, step).IsInt() {
				reason := "must be a percent with at most 2 decimals"
				if method == SplitShares {
					reason = "must be >= 0 in steps of 0.5"
				}
				return nil, apperr.Validation(map[string]string{field(i): reason})
			}
			weights[i] = w
			sum.Add(sum, w)
		}
		if wantSum != nil && sum.Cmp(wantSum) != 0 {
			return nil, apperr.New(apperr.SplitSumMismatch, "percentages must add up to 100")
		}
		if sum.Sign() == 0 {
			return nil, apperr.Validation(map[string]string{"splits": "total shares must be > 0"})
		}
		// raw_i = A·w_i/Σw is the same as A·pct_i/100 when Σpct = 100.
		amounts, err := money.Allocate(total, weights)
		if err != nil {
			return nil, fmt.Errorf("allocate %s: %w", method, err)
		}
		return amounts, nil

	default:
		return nil, apperr.Validation(map[string]string{"split_method": "must be equal, exact, percent or shares"})
	}
}

func checkMembers(fields map[string]string, name string, n int, id func(int) string) {
	seen := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		m := id(i)
		if m == "" {
			fields[fmt.Sprintf("%s[%d].member_id", name, i)] = "required"
		} else if seen[m] {
			fields[fmt.Sprintf("%s[%d].member_id", name, i)] = "duplicate member"
		}
		seen[m] = true
	}
}

// parseMinor accepts only plain digits ("800000"): no sign, no decimals.
func parseMinor(s string) (int64, bool) {
	if s == "" || strings.TrimLeft(s, "0123456789") != "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil
}

func sumMismatch(what string, want int64) error {
	return &apperr.Error{
		Code:    apperr.SplitSumMismatch,
		Message: what + " must add up to the expense amount",
		Details: map[string]any{"field": what, "expected": want},
	}
}
