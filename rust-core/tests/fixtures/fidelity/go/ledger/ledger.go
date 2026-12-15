package ledger

// Ledger keeps entries in order.
type Ledger struct {
	entries []Entry
}

// NewLedger returns an empty ledger.
func NewLedger() *Ledger {
	return &Ledger{}
}

// Add appends one entry.
func (l *Ledger) Add(e Entry) {
	l.entries = append(l.entries, e)
}

// Balance sums every entry.
func (l *Ledger) Balance() int {
	total := 0
	for _, e := range l.entries {
		total += e.Total()
	}
	return total
}
