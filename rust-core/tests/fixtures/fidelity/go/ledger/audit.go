package ledger

// Audit reports whether the ledger balances to a non-negative total.
func Audit(l *Ledger) bool {
	return l.Balance() >= 0 && l.Count() >= 0
}

func auditTrail(l *Ledger) []int {
	out := make([]int, 0, l.Count())
	for _, e := range l.entries {
		out = append(out, e.Total())
	}
	return out
}
