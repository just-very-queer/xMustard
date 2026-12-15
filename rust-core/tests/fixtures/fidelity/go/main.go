package main

import (
	"fmt"

	"example.com/fid/ledger"
	"example.com/fid/report"
	"example.com/fid/util"
)

func main() {
	l := ledger.NewLedger()
	l.Add(ledger.Entry{Amount: util.ParseAmount("12")})
	fmt.Println(report.Render(l))
}
