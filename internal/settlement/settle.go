package settlement

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"tripbunch/backend/internal/expense"
)

// Transfer is one line of a settlement plan: From pays To Amount (base currency, minor units).
type Transfer struct {
	FromMemberID string `json:"from_member_id"`
	ToMemberID   string `json:"to_member_id"`
	Amount       int64  `json:"amount"`
}

// ComputeBalances implements Data Contracts §6.4.1:
// balance(m) = Σ ledger delta of m + Σ paid settlements from m − Σ paid settlements to m.
// > 0 means m gets money back, < 0 means m owes.
func ComputeBalances(ledger []expense.LedgerEntry, paid []Transfer) map[string]int64 {
	b := make(map[string]int64)
	for _, e := range ledger {
		b[e.MemberID] += e.Delta
	}
	for _, s := range paid {
		b[s.FromMemberID] += s.Amount
		b[s.ToMemberID] -= s.Amount
	}
	return b
}

type party struct {
	memberID string
	amount   int64 // always > 0
}

// Minimize is the deterministic greedy of Data Contracts §6.4.2: the largest debtor pays the
// largest creditor, ties broken by member_id ascending; at most n−1 transfers. Same input →
// same output, so the app preview matches the server.
func Minimize(balances map[string]int64) ([]Transfer, error) {
	var sum int64
	var creditors, debtors []party
	for m, b := range balances {
		sum += b
		switch {
		case b > 0:
			creditors = append(creditors, party{m, b})
		case b < 0:
			debtors = append(debtors, party{m, -b})
		}
	}
	if sum != 0 {
		return nil, fmt.Errorf("minimize: balances sum to %d, want 0 (INV-SET-1)", sum)
	}

	byAmountDesc := func(a, b party) int {
		if c := cmp.Compare(b.amount, a.amount); c != 0 {
			return c
		}
		return strings.Compare(a.memberID, b.memberID)
	}
	out := make([]Transfer, 0, len(balances))
	for len(creditors) > 0 && len(debtors) > 0 {
		// ponytail: full re-sort per step is O(n² log n); fine for ≤ 50 members, use a heap if trips grow.
		slices.SortFunc(creditors, byAmountDesc)
		slices.SortFunc(debtors, byAmountDesc)
		c, d := &creditors[0], &debtors[0]
		x := min(c.amount, d.amount)
		out = append(out, Transfer{FromMemberID: d.memberID, ToMemberID: c.memberID, Amount: x})
		c.amount -= x
		d.amount -= x
		if c.amount == 0 {
			creditors = creditors[1:]
		}
		if d.amount == 0 {
			debtors = debtors[1:]
		}
	}
	return out, nil
}
