// Command xmustard-mcpschema generates and checks the published MCP tool contract
// (WS-N29): the nine tools' tools/list entries, per schema profile and protocol
// version, rendered from mcpserver's typed tool table.
//
//	xmustard-mcpschema            print the contract to stdout
//	xmustard-mcpschema -write     rewrite internal/mcpschema/testdata/tools_contract.json
//	xmustard-mcpschema -check     exit 1 (naming the diff) if the checked-in file drifted
//
// The package test (mcpschema.TestContractIsGenerated) runs the same check on every
// `go test ./...`, so a change to a tool type, bound, enum, description or output that
// does not reject its generated file fails CI without this command; the command is for
// regenerating and for a pre-commit diff.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"

	"xmustard/api-go/internal/mcpschema"
)

func main() {
	write := flag.Bool("write", false, "rewrite the checked-in generated contract")
	check := flag.Bool("check", false, "fail if the checked-in contract drifted from the tool table")
	path := flag.String("path", mcpschema.Path(), "generated contract path (default: the package's testdata file)")
	flag.Parse()

	want, err := mcpschema.Generate()
	if err != nil {
		fmt.Fprintln(os.Stderr, "xmustard-mcpschema:", err)
		os.Exit(1)
	}
	if *write {
		if err := mcpschema.WriteFile(*path); err != nil {
			fmt.Fprintln(os.Stderr, "xmustard-mcpschema:", err)
			os.Exit(1)
		}
		fmt.Printf("xmustard-mcpschema: wrote %s\n", *path)
		return
	}
	if *check {
		got, err := os.ReadFile(*path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "xmustard-mcpschema: read %s (regenerate with -write): %v\n", *path, err)
			os.Exit(1)
		}
		if !bytes.Equal(got, want) {
			fmt.Fprintf(os.Stderr, "xmustard-mcpschema: %s drifted from the tool table; regenerate with -write\n", *path)
			os.Exit(1)
		}
		fmt.Printf("xmustard-mcpschema: %s matches the tool table\n", *path)
		return
	}
	os.Stdout.Write(want)
}
