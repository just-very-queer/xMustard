package store

import "example.com/fid/ledger"

// Store keeps ledgers by name.
type Store struct {
	books map[string]*ledger.Ledger
}

// Open returns an empty store.
func Open() *Store {
	return &Store{books: map[string]*ledger.Ledger{}}
}

// Save keeps a ledger under a name.
func (s *Store) Save(name string, l *ledger.Ledger) {
	s.books[name] = l
}
