package main

import (
	"strings"
	"testing"

	"xmustard/api-go/internal/openaifake"
)

func TestRetriesAreShown(t *testing.T) {
	busy := openaifake.Turn{Status: 429, Headers: map[string]string{"Retry-After": "1"}}
	const line = "model call failed (rate_limit); retry 1 of 10 in 1.0 s"
	if code, out, errOut, _ := agent(t, []openaifake.Turn{busy, say("Done.")}); code != 0 || !strings.Contains(out+errOut, line) || !strings.Contains(out, "Done.") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	if code, out, errOut, _ := talk(t, "one\n", []openaifake.Turn{busy, say("Done.")}, console{}); code != 0 || !strings.Contains(out+errOut, line) {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
}
