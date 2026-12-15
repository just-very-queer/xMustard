package report

import (
	"example.com/fid/ledger"
	"example.com/fid/util"
)

// Render prints a ledger's balance.
func Render(l *ledger.Ledger) string {
	return Header() + util.FormatAmount(l.Balance())
}
