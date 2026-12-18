package workspaceops

import (
	"encoding/json"
	"testing"
)

// C-HUNKGROUND: ground's index section says how the working changes' dirty symbols were
// placed: by hunk, or for whole files with the cause; a core that does not say leaves
// both empty (omitted), never a claimed granularity.
func TestGroundIndexCarriesTheChangeGranularity(t *testing.T) {
	for _, tc := range []struct {
		name, raw, granularity, cause string
		breaks                        []string
	}{
		{
			name: "hunk",
			raw: `{"changed_files":[{"path":"a.go","change":"modified"}],"changed_files_total":1,"granularity":"hunk",` +
				`"dirty_symbols":[{"path":"a.go","symbol":"Run","qualified_name":"Run","kind":"Function","change":"signature",` +
				`"contract_break":true,"signature_change":"params 1→2"}],"dirty_symbols_total":1,"contract_breaks":1}`,
			granularity: "hunk",
			breaks:      []string{"Run in a.go (params 1→2)"},
		},
		{
			name: "file",
			raw: `{"changed_files":[],"changed_files_total":0,"dirty_symbols":[],"dirty_symbols_total":0,"contract_breaks":0,` +
				`"granularity":"file","granularity_cause":"the baseline commit abc is not in the repository (rebased away or garbage-collected)"}`,
			granularity: "file",
			cause:       "the baseline commit abc is not in the repository (rebased away or garbage-collected)",
			breaks:      []string{},
		},
		{
			name:   "older core",
			raw:    `{"changed_files":[],"changed_files_total":0,"dirty_symbols":[],"dirty_symbols_total":0,"contract_breaks":0}`,
			breaks: []string{},
		},
	} {
		var s groundingIndex
		if unknown := s.buildChanges(json.RawMessage(tc.raw)); len(unknown) != 0 {
			t.Fatalf("%s: unknown %v", tc.name, unknown)
		}
		if s.Granularity != tc.granularity || s.GranularityCause != tc.cause {
			t.Fatalf("%s: granularity %q cause %q", tc.name, s.Granularity, s.GranularityCause)
		}
		if len(s.BrokenContracts) != len(tc.breaks) || (len(tc.breaks) > 0 && s.BrokenContracts[0] != tc.breaks[0]) {
			t.Fatalf("%s: broken contracts %v", tc.name, s.BrokenContracts)
		}
		wire, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]any
		if err := json.Unmarshal(wire, &members); err != nil {
			t.Fatal(err)
		}
		if _, ok := members["granularity"]; ok != (tc.granularity != "") {
			t.Fatalf("%s: granularity on the wire = %v: %s", tc.name, ok, wire)
		}
	}
}
