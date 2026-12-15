package store

import "example.com/fid/ledger"

// Lookup returns a saved ledger, or a fresh one.
func (s *Store) Lookup(name string) *ledger.Ledger {
	if l, ok := s.books[name]; ok {
		return l
	}
	return ledger.NewLedger()
}

func warm(s *Store) {
	s.Save("default", s.Lookup("default"))
}
