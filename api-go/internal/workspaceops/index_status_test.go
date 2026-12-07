package workspaceops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// coreWithCoverage replaces XMUSTARD_CORE_BIN with a script whose `symbolgraph
// coverage` answer is coverage, keeping the rest of the ground fixture's answers.
func coreWithCoverage(t *testing.T, coverage string) {
	t.Helper()
	core := filepath.Join(t.TempDir(), "xmustard-core")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n" +
		"\"changetrack drift\") echo '{\"has_baseline\":true,\"stale\":false,\"head_changed\":false,\"dirty\":false,\"baseline_head\":\"abc\",\"baseline_indexed_at\":\"2026-09-25T00:00:00Z\",\"baseline_reason\":\"admin\"}' ;;\n" +
		"\"changetrack working-changes\") echo '{\"changed_files\":[],\"changed_files_total\":0,\"dirty_symbols\":[],\"contract_breaks\":0}' ;;\n" +
		"\"symbolgraph coverage\") cat <<'JSON'\n" + coverage + "\nJSON\n ;;\n" +
		"*) echo '{}' ;;\nesac\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
}

// WS-N20: ground carries the index-status payload of the generation that answered,
// with its provenance, generation and observed_at, and every count as the core
// serialized it — null stays null, so an unknown count never becomes 0.
func TestGroundCarriesIndexStatusOfTheAnsweringGeneration(t *testing.T) {
	dataDir, ws := seedGroundBenchWorkspace(t)
	coreWithCoverage(t, `{"complete":true,"languages":{"go":{"supported":1,"unsupported":0,"failed":0}},`+
		`"index_status":{"provenance":"snapshot","generation":12,"observed_at":"2026-12-07T00:00:00Z",`+
		`"files":9,"eligible_files":10,"chunks":40,"symbols":90,"references":180,"edges":270,"complete":true}}`)
	g, err := BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	st := g.IndexStatus
	if st == nil || st.Provenance != IndexProvenanceSnapshot || st.Generation == nil || *st.Generation != 12 ||
		st.ObservedAt != "2026-12-07T00:00:00Z" {
		t.Fatalf("index_status provenance/generation/observed_at = %+v", st)
	}
	if st.Files == nil || *st.Files != 9 || st.Chunks == nil || *st.Chunks != 40 || st.Symbols == nil || *st.Symbols != 90 {
		t.Fatalf("counts = %+v", st)
	}
	if slices.Contains(unknownFields(g), "index_status") {
		t.Fatalf("a reported index_status must not be unknown: %+v", g.Unknown)
	}

	// an advisory payload keeps its nulls: the wire must show null, never 0
	coreWithCoverage(t, `{"complete":true,"languages":{},"index_status":{"provenance":"advisory",`+
		`"generation":null,"observed_at":"2026-12-07T00:00:00Z","files":null,"eligible_files":null,`+
		`"chunks":null,"symbols":null,"references":null,"edges":null,"complete":null}}`)
	g, err = BuildSessionGrounding(dataDir, ws)
	if err != nil {
		t.Fatal(err)
	}
	if g.IndexStatus == nil || g.IndexStatus.Provenance != IndexProvenanceAdvisory || g.IndexStatus.Generation != nil ||
		g.IndexStatus.Files != nil || g.IndexStatus.Chunks != nil || g.IndexStatus.Symbols != nil {
		t.Fatalf("advisory index_status = %+v", g.IndexStatus)
	}
	raw, _ := json.Marshal(g)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	adv, _ := wire["index_status"].(map[string]any)
	if adv["files"] != nil || adv["chunks"] != nil || adv["symbols"] != nil || adv["generation"] != nil {
		t.Fatalf("advisory counts must be null on the wire: %s", raw)
	}
	if adv["provenance"] != "advisory" || adv["observed_at"] != "2026-12-07T00:00:00Z" {
		t.Fatalf("advisory provenance/observed_at = %v", adv)
	}
}

// A core that reports no index_status, an unknown provenance or no observed_at
// leaves the field null and listed unknown: a caller could not otherwise tell which
// generation the counts describe.
func TestGroundReportsMissingOrUntrustedIndexStatusAsUnknown(t *testing.T) {
	dataDir, ws := seedGroundBenchWorkspace(t)
	for name, coverage := range map[string]string{
		"absent":                   `{"complete":true,"languages":{"go":{"supported":1,"unsupported":0,"failed":0}}}`,
		"unknown provenance":       `{"complete":true,"languages":{},"index_status":{"provenance":"guessed","generation":1,"observed_at":"2026-12-07T00:00:00Z","files":1}}`,
		"no observed_at":           `{"complete":true,"languages":{},"index_status":{"provenance":"live","generation":1,"files":1}}`,
		"live without generation":  `{"complete":true,"languages":{},"index_status":{"provenance":"live","observed_at":"2026-12-07T00:00:00Z","files":1}}`,
		"advisory with generation": `{"complete":true,"languages":{},"index_status":{"provenance":"advisory","generation":4,"observed_at":"2026-12-07T00:00:00Z","files":1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			coreWithCoverage(t, coverage)
			g, err := BuildSessionGrounding(dataDir, ws)
			if err != nil {
				t.Fatal(err)
			}
			if g.IndexStatus != nil {
				t.Fatalf("untrusted index_status was kept: %+v", g.IndexStatus)
			}
			if !slices.Contains(unknownFields(g), "index_status") {
				t.Fatalf("index_status not listed unknown: %+v", g.Unknown)
			}
			raw, _ := json.Marshal(g)
			var wire map[string]any
			_ = json.Unmarshal(raw, &wire)
			if v, ok := wire["index_status"]; !ok || v != nil {
				t.Fatalf("unknown index_status must be null on the wire: %s", raw)
			}
		})
	}
}
