package workspaceops

import (
	"fmt"
	"testing"

	"xmustard/api-go/internal/govstore"
)

// BenchmarkRecall1k measures ranked recall over 1,000 promoted memories (WS-12: recall
// p50 on the store must not be worse than the JSON baseline).
func BenchmarkRecall1k(b *testing.B) {
	dir := b.TempDir()
	ws := "wsRecallBench"
	entries := make([]ContextEntry, 0, 1000)
	for i := 0; i < 1000; i++ {
		title := fmt.Sprintf("entry %d", i)
		content := fmt.Sprintf("memory body %d about widgets gadgets pipelines caches topic%d", i, i%50)
		entries = append(entries, ContextEntry{
			ID: fmt.Sprintf("b%04d", i), WorkspaceID: ws, Title: title, Content: content, Source: "author",
			Permission: "readonly", Status: "verified", Promoted: true, RequiredVerifications: 1,
			Verifications: []ContextVerification{{Agent: "peer", Approve: true, At: "2026-06-01T00:00:00Z"}},
			SearchTokens:  memoryTokenList(title + " " + content),
			CreatedAt:     fmt.Sprintf("2026-06-01T00:00:00.%09dZ", i),
			UpdatedAt:     fmt.Sprintf("2026-06-01T00:00:00.%09dZ", i),
		})
	}
	if err := saveContextEntries(dir, ws, entries); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := RecallContext(dir, ws, "gadgets topic7", nil, 8); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRecall1kWithRetired measures the recall's reference pass (PAR-RCL-09) over a
// workspace with a long retired history, which BenchmarkRecall1k has none of: 1,000 served
// memories that each CITE a retired ctx_ id in prose, plus 1,000 retired entries carrying
// those ids. It is the benchmark the reference pass's cost is judged by — the pass looks up
// only the ids the page references (not the whole retired history), profiles each cited
// target once and offers its candidates; the served-only benchmark has no citations and
// returns before the pass does any work.
func BenchmarkRecall1kWithRetired(b *testing.B) {
	dir := b.TempDir()
	ws := "wsRecallBenchRetired"
	entries := make([]ContextEntry, 0, 2000)
	for i := 0; i < 2000; i++ {
		title := fmt.Sprintf("entry %d", i)
		content := fmt.Sprintf("memory body %d about widgets gadgets pipelines caches topic%d", i, i%50)
		id := fmt.Sprintf("b%04d", i)
		if i >= 1000 {
			// a retired entry whose id the matching served entry cites
			id = fmt.Sprintf("ctx_%04d", i-1000)
		} else {
			// the served entry cites its retired counterpart by id in prose
			content += " as decided in " + fmt.Sprintf("ctx_%04d", i)
		}
		e := ContextEntry{
			ID: id, WorkspaceID: ws, Title: title, Content: content, Source: "author",
			Permission: "readonly", Status: "verified", Promoted: true, RequiredVerifications: 1,
			Verifications: []ContextVerification{{Agent: "peer", Approve: true, At: "2026-06-01T00:00:00Z"}},
			SearchTokens:  memoryTokenList(title + " " + content),
			CreatedAt:     fmt.Sprintf("2026-06-01T00:00:00.%09dZ", i),
			UpdatedAt:     fmt.Sprintf("2026-06-01T00:00:00.%09dZ", i),
		}
		if i >= 1000 {
			e.Lifecycle = govstore.LifecycleArchived // the second thousand is retired history
		}
		entries = append(entries, e)
	}
	if err := saveContextEntries(dir, ws, entries); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := RecallContext(dir, ws, "gadgets topic7", nil, 8); err != nil {
			b.Fatal(err)
		}
	}
}
