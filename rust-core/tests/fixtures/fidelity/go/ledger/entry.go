package ledger

// Entry is one booked amount.
type Entry struct {
	Amount int
	Fee    int
}

// Total is the amount with its fee.
func (e Entry) Total() int {
	return e.Amount + e.Fee
}

// Count returns how many entries the ledger holds.
func (l *Ledger) Count() int {
	return len(l.entries)
}
