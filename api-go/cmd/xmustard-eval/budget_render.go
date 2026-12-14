package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/toolbudget"
	"xmustard/api-go/internal/workspaceops"
)

// budget-render is the context-cost harness of the retrieval NL bench (EVAL-NL,
// scripts/bench/retrieval_nl.py). The bench ranks its gold queries against the resident
// core worker; to know how many characters an agent reads before the first gold hit,
// it renders each core search page here through the code an agent's search call runs:
// the page shape the API gives it (workspaceops.SearchPageShape: next_cursor and the
// feedback re-encoding) and the search tool's output-budget ladder (toolbudget) at the
// tool's default max_chars, which the MCP search tool always sends.
//
//	xmustard-eval budget-render [--max-chars N] < pages.jsonl > rendered.jsonl
//
// Each input line is {"workspace_id": W, "query": Q, "result": <core search result>};
// each output line is {"text": <the rendered JSON as a string>, "chars": <its length
// in characters>}, in input order. The text is carried as a string so the bench counts
// the exact characters, not a re-encoding of them.
//
// A delivered MCP call retains a reduced result as evidence and the budget report names
// its handle and URI. The harness has no evidence store, so it names a fixed handle of
// the production format (evidence.HandlePrefix and 43 base64url characters) and its
// production URI: the report then has the length a real one has.
func cmdBudgetRender(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("budget-render", flag.ContinueOnError)
	fs.SetOutput(stderr)
	spec, _ := toolbudget.For("search")
	maxChars := fs.Int("max-chars", spec.DefaultMaxChars, "search max_chars (the MCP tool's default when omitted)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "budget-render: unexpected arguments:", strings.Join(fs.Args(), " "))
		return 2
	}
	if *maxChars < toolbudget.MinMaxChars || *maxChars > toolbudget.MaxMaxChars {
		fmt.Fprintf(stderr, "budget-render: --max-chars must be within %d..%d\n", toolbudget.MinMaxChars, toolbudget.MaxMaxChars)
		return 2
	}
	if err := budgetRender(stdin, stdout, *maxChars); err != nil {
		fmt.Fprintln(stderr, "budget-render:", err)
		return 1
	}
	return 0
}

// renderInput is one input line of budget-render.
type renderInput struct {
	WorkspaceID string          `json:"workspace_id"`
	Query       string          `json:"query"`
	Result      json.RawMessage `json:"result"`
}

// renderOutput is one output line of budget-render.
type renderOutput struct {
	Text  string `json:"text"`
	Chars int    `json:"chars"`
}

// fixedRecoveryHandle has the production handle's length: the prefix and 32 bytes of
// base64url without padding.
var fixedRecoveryHandle = evidence.HandlePrefix + strings.Repeat("A", 43)

func budgetRender(stdin io.Reader, stdout io.Writer, maxChars int) error {
	sc := bufio.NewScanner(stdin)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	line := 0
	for sc.Scan() {
		line++
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var in renderInput
		if err := json.Unmarshal(sc.Bytes(), &in); err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
		text, err := renderSearchPage(in, maxChars)
		if err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
		if err := enc.Encode(renderOutput{Text: text, Chars: utf8.RuneCountInString(text)}); err != nil {
			return err
		}
	}
	return sc.Err()
}

// renderSearchPage renders one core search page as an agent's search call receives it.
func renderSearchPage(in renderInput, maxChars int) (string, error) {
	if in.WorkspaceID == "" {
		return "", errors.New("workspace_id is required")
	}
	if len(in.Result) == 0 || !json.Valid(in.Result) {
		return "", errors.New("result must be a JSON search result")
	}
	spec, _ := toolbudget.For("search")
	shaped := workspaceops.SearchPageShape(in.WorkspaceID, in.Query, in.Result)
	var page struct {
		Offset int `json:"offset"`
	}
	_ = json.Unmarshal(shaped, &page)
	q := url.Values{"q": {in.Query}}
	out, err := spec.Apply(shaped, toolbudget.Request{MaxChars: maxChars},
		toolbudget.Page{Offset: page.Offset, Cursor: workspaceops.SearchCursor(in.WorkspaceID, q, "")},
		func() toolbudget.Recovery {
			return toolbudget.Recovery{Handle: fixedRecoveryHandle, URI: evidence.ResourceURI(fixedRecoveryHandle, in.WorkspaceID)}
		})
	if err != nil {
		return "", err
	}
	return string(out), nil
}
