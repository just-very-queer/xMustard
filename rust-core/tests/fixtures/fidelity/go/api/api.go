package api

import (
	"example.com/fid/report"
	"example.com/fid/store"
)

// Serve renders the default ledger.
func Serve() string {
	s := store.Open()
	return report.Render(s.Lookup("default"))
}
