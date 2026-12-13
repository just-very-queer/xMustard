package govstore

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// stemCorpus is words whose Porter keys exercise every step: the classic Porter paper's
// examples, the SQLite porter.c ones, and the code-shaped words a memory query holds.
const stemCorpus = `caresses ponies ties caress cats feed agreed plastered bled motoring sing
conflated troubled sized hopping tanned falling hissing fizzed failing filing happy sky
relational conditional rational valenci hesitanci digitizer conformabli radicalli
differentli vileli analogousli vietnamization predication operator feudalism decisiveness
hopefulness callousness formaliti sensitiviti sensibiliti triplicate formative formalize
electriciti electrical hopeful goodness revival allowance inference airliner gyroscopic
adjustable defensible irritant replacement adjustment dependent adoption homologou
communism activate angulariti homologous effective bowdlerize probate rate cease
controll roll cache caches cached caching invalidation invalidate invalidations running
runs ran connection connections database databases query queries querying user users
ids tokenizer tokens general generalization organizations communicate
communication generalization generalizations ability abilities activate activation
frightened agreements disagreements consigned knocking connected connecting generative
generation generations processed processes processing generator generators`

// TestStemMatchesTheFTSTokenizer proves the Porter key against the corpus's own tokenizer,
// not against a copy of the algorithm: for every word, the live FTS5 index (the same
// 'porter unicode61 remove_diacritics 2' memory_fts uses) stores exactly the key Stem
// returns. A drift here would make the echo discount's equality wrong in a way no unit
// test of the steps alone would catch.
func TestStemMatchesTheFTSTokenizer(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE t USING fts5(x, tokenize='porter unicode61 remove_diacritics 2')`,
		`CREATE VIRTUAL TABLE tv USING fts5vocab('t', 'instance')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	words := strings.Fields(stemCorpus)
	for i, w := range words {
		if _, err := db.Exec(`INSERT INTO t(rowid, x) VALUES (?, ?)`, i+1, w); err != nil {
			t.Fatalf("index %q: %v", w, err)
		}
	}
	// the instance vocabulary reports one row per indexed occurrence: term, rowid, column,
	// offset. Same-term forms in the corpus therefore repeat, which is what proves every
	// word maps to the right key rather than only one word per distinct key.
	rows, err := db.Query(`SELECT term, doc FROM tv ORDER BY doc, "offset"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var term string
		var doc int
		if err := rows.Scan(&term, &doc); err != nil {
			t.Fatal(err)
		}
		if doc < 1 || doc > len(words) {
			t.Fatalf("vocab doc %d out of range", doc)
		}
		if got := Stem(words[doc-1]); got != term {
			t.Errorf("Stem(%q) = %q, FTS5 tokenizer stores %q", words[doc-1], got, term)
		}
		seen++
	}
	if seen == 0 {
		t.Fatal("the instance vocabulary listed nothing")
	}
}

// TestStemFoldsLikeTheTokenizer covers the cases the corpus cannot: case, diacritics and
// a precomposed form, each of which unicode61 folds before porter runs. An underscore is
// NOT one of them: unicode61 splits on it, so "user_id" is two terms before Stem ever
// sees one, which is why the recall history is built from ftsQuery's terms, not from
// memoryTokens' underscore-keeping tokens.
func TestStemFoldsLikeTheTokenizer(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"CACHES", "cach"},
		{"Café", "cafe"},
		{"café", "cafe"}, // decomposed é
		{"naïveté", "naivet"},
		{"Zürich", "zurich"},
		{"abc123def", "abc123def"},
		{"日本語", "日本語"},
	} {
		if got := Stem(c.in); got != c.want {
			t.Errorf("Stem(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestQueryTermsKeepsTheScoredTerms pins the list recall derives its history from: the
// words ftsQuery keeps, lowercased, de-duplicated, in order and cut at maxQueryTerms.
func TestQueryTermsKeepsTheScoredTerms(t *testing.T) {
	if got := QueryTerms("Cache the CACHE, cache!"); len(got) != 2 || got[0] != "cache" || got[1] != "the" {
		t.Fatalf("de-duplicated terms = %v", got)
	}
	var many []string
	for i := 0; i < maxQueryTerms+10; i++ {
		many = append(many, "w"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	got := QueryTerms(strings.Join(many, " "))
	if len(got) != maxQueryTerms {
		t.Fatalf("a long query kept %d terms, want the %d-term limit", len(got), maxQueryTerms)
	}
	if got[len(got)-1] != many[maxQueryTerms-1] {
		t.Fatalf("the limit must keep a prefix in order: last %q, want %q", got[len(got)-1], many[maxQueryTerms-1])
	}
}
