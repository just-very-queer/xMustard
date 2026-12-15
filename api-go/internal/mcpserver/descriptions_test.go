package mcpserver

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// toolDescriptionBudget caps the bytes agents read in tools/list every session.
// The nine descriptions totalled 1808 bytes before search/impact/recall were rewritten
// to state their limits; they totalled 1794, 1735 once search described BM25 (WS-18),
// 1703 once impact described the resolved graph (WS-35), 1699 with impact's path=
// clause (WS-FIX-05) merged into it, and 1697 once search named mode=symbol in place of
// pattern mode's example (WS-36).
// Lower this when one shrinks; do not raise it.
const toolDescriptionBudget = 1697

// Descriptions are an agent's only model of a tool. search, impact and recall must
// name the heuristics they run on, so an agent does not read a name-level fuzzy match
// as conceptual search, a lexical edge as a resolved call, or a shared path as a
// contradiction.
func TestToolDescriptionsStateImplementationLimits(t *testing.T) {
	want := map[string][]string{
		// bodies are searched by BM25 over chunks (WS-18); the trigram lane is typo
		// tolerance, not meaning.
		"search": {"bm25", "function bodies", "doc sections", "typo tolerance (not meaning)", "rrf (k=60)", "ast-grep"},
		// Go, TS/JS, Rust, Python and Java walk resolved symbol edges (WS-35, WS-39),
		// other languages lexical name matches; every answer states its completeness.
		// path= is the file-level lexical walk (WS-FIX-05).
		"impact": {"go/ts/rust/python/java edges resolved", "others by name", "leads, not proof", "completeness",
			"per-hop edges", "path= → a file's lexical referrers"},
		// paths alone gate results; no args ranks by working-tree overlap; conflicts are
		// labeled candidates (WS-27), so a shared path is its own tier, not a contradiction.
		"recall": {"conflicts: claim/contradiction/path overlap", "non-matches dropped", "working-tree overlap"},
	}
	for name, phrases := range want {
		tl, ok := ToolByName(name)
		if !ok {
			t.Fatalf("tool %q missing", name)
		}
		desc := strings.ToLower(tl.Description)
		for _, p := range phrases {
			if !strings.Contains(desc, p) {
				t.Errorf("%s description must state %q; got %q", name, p, tl.Description)
			}
		}
	}
	stale := map[string][]string{
		"search": {"lexical+semantic", "not function bodies", "semantic"},
		"impact": {"transitive dependents", "dependency path", "lexical reference graph", "undirected", "defining files",
			"go/ts edges are resolved"},
		"recall": {"recency top-n", "path overlap, not contradiction"},
	}
	for name, phrases := range stale {
		tl, _ := ToolByName(name)
		for _, p := range phrases {
			if strings.Contains(strings.ToLower(tl.Description), p) {
				t.Errorf("%s description still claims %q: %q", name, p, tl.Description)
			}
		}
	}
}

// The explain documentation in the docs resource names the same resolved families as the
// impact description (WS-35, WS-39), and no longer only Go and TS/JS.
func TestExplainDocNamesTheResolvedFamilies(t *testing.T) {
	text := toolsDoc()
	if !strings.Contains(text, "Go, TS/JS, Rust, Python and Java edges are resolved; other languages answer "+
		"incoming references by name") {
		t.Errorf("explain docs must name the five resolved families")
	}
	if strings.Contains(text, "Go and TS/JS edges are resolved") {
		t.Errorf("explain docs still claim only Go and TS/JS edges are resolved")
	}
}

func TestToolDescriptionsStayWithinBudget(t *testing.T) {
	total := 0
	for _, tl := range Tools() {
		total += len(tl.Description)
	}
	if total > toolDescriptionBudget {
		t.Fatalf("tool descriptions total %d bytes, over the %d-byte budget", total, toolDescriptionBudget)
	}
}

// The Pi extension mirrors Tools() verbatim; its live e2e diff only runs in the
// harness, so catch a description edited on one side here.
func TestPiMirrorCarriesGoDescriptions(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "integrations", "pi", "src", "tools.ts"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("integrations/pi not present in this checkout")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range Tools() {
		if !strings.Contains(string(src), `"`+tl.Description+`"`) {
			t.Errorf("integrations/pi/src/tools.ts does not carry the %s description verbatim", tl.Name)
		}
	}
}
