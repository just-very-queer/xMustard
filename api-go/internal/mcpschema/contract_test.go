package mcpschema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"xmustard/api-go/internal/mcpserver"
)

// The generated contract is the one published MCP tool contract (WS-N29): every schema
// profile, every protocol version, every tool. Regenerate with
// `go generate ./api-go/internal/mcpserver`; a deliberate change to a tool's type,
// bound, enum, description or output must reject this file, so a change that forgets to
// regenerate fails here instead of drifting from what clients are told.
func TestContractIsGenerated(t *testing.T) {
	want, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(Path())
	if err != nil {
		t.Fatalf("read %s (regenerate with go generate ./api-go/internal/mcpserver): %v", Path(), err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s drifted from the tool table; regenerate with go generate ./api-go/internal/mcpserver\n%s",
			Path(), firstDiff(got, want))
	}
}

// firstDiff names the first line the generated file and the table disagree on, so a
// regeneration failure points at the change rather than the whole 90 KB file.
func firstDiff(got, want []byte) string {
	g, w := bytes.Split(got, []byte("\n")), bytes.Split(want, []byte("\n"))
	for i := 0; i < len(g) || i < len(w); i++ {
		var gl, wl []byte
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if !bytes.Equal(gl, wl) {
			return fmt.Sprintf("first difference at line %d:\n  file: %s\n  table: %s", i+1, gl, wl)
		}
	}
	return "files differ in trailing bytes"
}

// The contract covers the nine tools in advertised order, and each profile/version
// block the server renders, with no tool missing.
func TestContractCoversEveryToolProfileAndVersion(t *testing.T) {
	c, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	typed := mcpserver.Tools()
	if len(c.Tools) != 9 {
		t.Fatalf("contract names %d tools, want the nine-tool surface", len(c.Tools))
	}
	for i, tl := range typed {
		if c.Tools[i] != tl.Name {
			t.Fatalf("contract tool %d is %q, want %q", i, c.Tools[i], tl.Name)
		}
	}
	versions := mcpserver.ProtocolVersions()
	var profiles []string
	for _, p := range c.Profiles {
		profiles = append(profiles, p.Profile)
		if len(p.Versions) != len(versions) {
			t.Fatalf("%s: %d version blocks, want %d", p.Profile, len(p.Versions), len(versions))
		}
		for vi, v := range p.Versions {
			if v.ProtocolVersion != versions[vi] {
				t.Fatalf("%s: version block %d is %q, want %q", p.Profile, vi, v.ProtocolVersion, versions[vi])
			}
			if len(v.Tools) != len(typed) {
				t.Fatalf("%s %s: %d tools, want %d", p.Profile, v.ProtocolVersion, len(v.Tools), len(typed))
			}
			for ti, raw := range v.Tools {
				var entry struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(raw, &entry); err != nil {
					t.Fatalf("%s %s tool %d: %v", p.Profile, v.ProtocolVersion, ti, err)
				}
				if entry.Name != typed[ti].Name {
					t.Fatalf("%s %s tool %d is %q, want %q", p.Profile, v.ProtocolVersion, ti, entry.Name, typed[ti].Name)
				}
			}
		}
	}
	if len(profiles) != 2 || profiles[0] != "lean" || profiles[1] != "full" {
		t.Fatalf("profiles %v, want [lean full]", profiles)
	}
}

// The round trip: the published input schema inside each generated entry validates
// exactly what the typed tool validates. tools/call accepts the union of Args and
// Advanced (and folds aliases), so the published schema must advertise every one of
// them across the two profiles, and each published property must carry the same type,
// bounds, enum and length as the typed Arg. A property the entry names that the typed
// tool does not take, or a typed bound the entry loses, is a drift.
func TestPublishedSchemaRoundTripsTheToolType(t *testing.T) {
	contract, err := Load(Path())
	if err != nil {
		t.Fatal(err)
	}
	byProfile := map[string]map[string][]map[string]any{}
	for _, p := range contract.Profiles {
		byProfile[p.Profile] = map[string][]map[string]any{}
		for _, v := range p.Versions {
			entries := make([]map[string]any, 0, len(v.Tools))
			for _, raw := range v.Tools {
				var e map[string]any
				if err := json.Unmarshal(raw, &e); err != nil {
					t.Fatal(err)
				}
				entries = append(entries, e)
			}
			byProfile[p.Profile][v.ProtocolVersion] = entries
		}
	}
	for _, profile := range []mcpserver.SchemaProfile{mcpserver.SchemaLean, mcpserver.SchemaFull} {
		for _, version := range mcpserver.ProtocolVersions() {
			entries := byProfile[string(profile)][version]
			for _, e := range entries {
				name := e["name"].(string)
				tl, ok := mcpserver.ToolByName(name)
				if !ok {
					t.Fatalf("%s: unknown tool %q", profile, name)
				}
				schema, ok := e["inputSchema"].(map[string]any)
				if !ok {
					t.Fatalf("%s %s: no inputSchema", profile, name)
				}
				props, _ := schema["properties"].(map[string]any)
				if schema["additionalProperties"] != false {
					t.Errorf("%s %s: published schema is not closed", profile, name)
				}
				// Every argument tools/call accepts is published as a property under one
				// of the two profiles; here each profile publishes its own set.
				var want []mcpserver.Arg
				if profile == mcpserver.SchemaLean {
					want = tl.Args
				} else {
					want = append(append([]mcpserver.Arg{}, tl.Args...), tl.Advanced...)
				}
				wantNames := map[string]bool{}
				for _, a := range want {
					wantNames[a.Name] = true
					p, ok := props[a.Name].(map[string]any)
					if !ok {
						t.Errorf("%s %s: published schema omits the typed argument %q", profile, name, a.Name)
						continue
					}
					assertPropertyMatchesArg(t, profile, name, a, p, schema)
				}
				for prop := range props {
					if !wantNames[prop] {
						t.Errorf("%s %s: published schema names %q, which the typed tool does not take under this profile", profile, name, prop)
					}
				}
			}
		}
	}
}

// assertPropertyMatchesArg pins one published property to its typed Arg: type, enum,
// integer/number bounds, string length, and required membership.
func assertPropertyMatchesArg(t *testing.T, profile mcpserver.SchemaProfile, tool string, a mcpserver.Arg, p map[string]any, schema map[string]any) {
	t.Helper()
	if p["type"] != a.Type {
		t.Errorf("%s %s.%s: type %v, typed %q", profile, tool, a.Name, p["type"], a.Type)
	}
	if a.Desc != "" && p["description"] != a.Desc {
		t.Errorf("%s %s.%s: description drifted from the typed Arg", profile, tool, a.Name)
	}
	if a.Type == "integer" || a.Type == "number" {
		if p["minimum"] != float64(a.Min) || p["maximum"] != float64(a.Max) {
			t.Errorf("%s %s.%s: published bounds %v..%v, typed %d..%d", profile, tool, a.Name, p["minimum"], p["maximum"], a.Min, a.Max)
		}
	}
	if a.MaxLen > 0 {
		if p["maxLength"] != float64(a.MaxLen) {
			t.Errorf("%s %s.%s: published maxLength %v, typed %d", profile, tool, a.Name, p["maxLength"], a.MaxLen)
		}
	}
	// A list's elements are checked on tools/call, so its published property carries no
	// enum; every other enum is published and must match the typed one.
	if len(a.Enum) > 0 && !a.List {
		pub, _ := p["enum"].([]any)
		if len(pub) != len(a.Enum) {
			t.Fatalf("%s %s.%s: published enum has %d values, typed %d", profile, tool, a.Name, len(pub), len(a.Enum))
		}
		for i, v := range a.Enum {
			if pub[i] != v {
				t.Errorf("%s %s.%s: enum[%d] %v, typed %q", profile, tool, a.Name, i, pub[i], v)
			}
		}
	} else if _, ok := p["enum"]; ok && a.List {
		t.Errorf("%s %s.%s: a list property carries an enum", profile, tool, a.Name)
	}
	required, _ := schema["required"].([]any)
	isRequired := false
	for _, r := range required {
		if r == a.Name {
			isRequired = true
			break
		}
	}
	if isRequired != a.Required {
		t.Errorf("%s %s.%s: published required=%v, typed %v", profile, tool, a.Name, isRequired, a.Required)
	}
}

// The two latest-version goldens mcpserver publishes (and integrations/pi mirrors) are
// the contract's own latest-version slices: one generated contract and the goldens
// cannot disagree, so a tool change that regenerates one and not the other fails here
// as well as in the snapshot test.
func TestLatestVersionGoldensAreTheContractSlice(t *testing.T) {
	contract, err := Load(Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		profile string
		golden  string
	}{
		{"lean", "../mcpserver/testdata/tools_list.json"},
		{"full", "../mcpserver/testdata/tools_list_full.json"},
	} {
		var doc struct {
			ProtocolVersion string           `json:"protocolVersion"`
			Tools           []map[string]any `json:"tools"`
		}
		raw, err := os.ReadFile(tc.golden)
		if err != nil {
			t.Fatalf("read %s: %v", tc.golden, err)
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", tc.golden, err)
		}
		var block []map[string]any
		for _, p := range contract.Profiles {
			if p.Profile != tc.profile {
				continue
			}
			for _, v := range p.Versions {
				if v.ProtocolVersion != doc.ProtocolVersion {
					continue
				}
				for _, raw := range v.Tools {
					var e map[string]any
					if err := json.Unmarshal(raw, &e); err != nil {
						t.Fatal(err)
					}
					block = append(block, e)
				}
			}
		}
		if block == nil {
			t.Fatalf("%s: no %s block at %s in the contract", tc.golden, tc.profile, doc.ProtocolVersion)
		}
		if len(block) != len(doc.Tools) {
			t.Fatalf("%s: %d entries, contract has %d", tc.golden, len(doc.Tools), len(block))
		}
		for i := range block {
			if !reflect.DeepEqual(block[i], doc.Tools[i]) {
				t.Fatalf("%s entry %d differs from the contract's %s %s slice; regenerate both with go generate ./api-go/internal/mcpserver",
					tc.golden, i, tc.profile, doc.ProtocolVersion)
			}
		}
	}
}

// The published contract is a byte-stable file: two generations of the same table are
// identical, so a diff means a real change rather than map iteration order.
func TestGenerateIsStable(t *testing.T) {
	a, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two generations of one tool table differ")
	}
	if bytes.Contains(a, []byte("\t")) {
		t.Fatal("generated contract contains tabs; it is indented two spaces for review")
	}
}

// A deliberate type change must require regenerating the contract: a copy of one tool
// entry with a single bound raised renders differently, so the published file a reader
// reviews cannot silently keep a stale bound. This is the drift check's own proof — it
// fails if generation stopped reading the typed field it claims to.
func TestDeliberateTypeChangeChangesThePublishedEntry(t *testing.T) {
	impact, ok := mcpserver.ToolByName("impact")
	if !ok {
		t.Fatal("impact missing")
	}
	var idx = -1
	for i, a := range impact.Args {
		if a.Name == "max_depth" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("impact has no max_depth argument")
	}
	// A shallow copy of the Tool with a fresh Args slice, so the package-level table is
	// untouched and the change is visible only to this test.
	raised := *impact
	raised.Args = append([]mcpserver.Arg{}, impact.Args...)
	raised.Args[idx].Max = impact.Args[idx].Max + 1

	before, _ := json.Marshal(impact.ListEntry("2025-06-18", mcpserver.SchemaLean))
	after, _ := json.Marshal(raised.ListEntry("2025-06-18", mcpserver.SchemaLean))
	if bytes.Equal(before, after) {
		t.Fatal("raising max_depth's typed bound did not change impact's published entry")
	}
	if !bytes.Contains(after, []byte(`"maximum":33`)) {
		t.Fatalf("the raised bound is not in the published entry: %s", after[:min(len(after), 400)])
	}
}
