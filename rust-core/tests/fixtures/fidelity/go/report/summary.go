package report

import "example.com/fid/ledger"

// Header is the report title.
func Header() string {
	return "balance: "
}

// Summary says whether the ledger passes its audit.
func Summary(l *ledger.Ledger) string {
	if ledger.Audit(l) {
		return Header() + "ok"
	}
	return Header() + "failed"
}
