package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Hand-calculated gold tests for the WS-N30 retrieval lane. Every expected number below
// is worked out by hand and written in the table, so a change to the scoring has to move
// a hand calculation rather than a copied fixture value.

const plantedSecret = "sk-proj-eval02PlantedSecretThatMustNeverReachTheModel0000"

// hits tags each ranked hit with its own tool-result index, so n hits are n ranked
// results (one result listing several symbols of a file is one delivery, not n).
func hits(hs ...goldHit) []goldHit {
	for i := range hs {
		hs[i].Result = i
	}
	return hs
}

func goldTask() *Task {
	return &Task{ID: "g", GroundTruthMode: GoldOwn, Granularity: GranularitySpan,
		GoldFiles: []string{"calc/calc.go"}, GoldSpans: []GoldSpan{
			{Path: "calc/calc.go", Start: 13, End: 17, StartByte: 100, EndByte: 200, Measured: true},
			{Path: "calc/calc.go", Start: 19, End: 30, StartByte: 200, EndByte: 400, Measured: true},
		}}
}

func TestScoreGoldSpanCoverageAndAUCByHand(t *testing.T) {
	task := goldTask()
	// Deliveries: delivery 0 hits nothing gold; delivery 1 hits the second span;
	// delivery 2 hits the first span; delivery 3 hits the second again (redundant).
	delivered := []goldHit{
		{Path: "other.go", Start: 1, End: 2},
		{Path: "calc/calc.go", Start: 25, End: 25},
		{Path: "calc/calc.go", Start: 14, End: 14},
		{Path: "calc/calc.go", Start: 20, End: 20},
	}
	for i := range delivered {
		delivered[i].Result = i
	}
	g := scoreGold(task, delivered, nil, len(delivered), nil, 4, 2000, 4000)
	if g == nil || g.Items != 2 || g.Covered != 2 {
		t.Fatalf("coverage by hand: 2 of 2 spans; got %+v", g)
	}
	if g.Coverage != 1 {
		t.Fatalf("coverage %v, want 1", g.Coverage)
	}
	// Redundancy: one of the two covered spans was delivered twice => 1/2.
	if g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 0.5 {
		t.Fatalf("redundancy %+v, want 1/2", g)
	}
	// Byte spans: 100 bytes + 200 bytes gold, both covered.
	if g.SpanBytesTotal != 300 || g.SpanBytesCovered != 300 {
		t.Fatalf("byte spans %d/%d, want 300/300", g.SpanBytesCovered, g.SpanBytesTotal)
	}
	// AUC by hand: the first hit is at rank 1 (0-based), the second at rank 2. With
	// gold=2 and 4 deliveries, the fraction of gold covered after each delivery is
	// 0, 0.5, 1.0, 1.0, and AUC-Coverage is their mean: 2.5/4 = 0.625.
	if g.AUCCoverage == nil || *g.AUCCoverage != 0.625 {
		t.Fatalf("AUC %v, want 0.625", g.AUCCoverage)
	}
	// Normalisation by hand: coverage 1.0 over 4 calls = 0.25/call; over 2.0 s = 0.5/s;
	// 4000 bytes at the bytes/4 estimate is 1000 tokens, so 1.0 / 1.0k = 1.0.
	if g.CoveragePerCall == nil || *g.CoveragePerCall != 0.25 || g.CoveragePerSec == nil || *g.CoveragePerSec != 0.5 ||
		g.CoveragePerKToken == nil || *g.CoveragePerKToken != 1 {
		t.Fatalf("normalisation %+v", g)
	}
	if g.Ranks == nil || len(g.Ranks) != 2 || g.Ranks[0] != 1 || g.Ranks[1] != 2 {
		t.Fatalf("ranks %v, want [1 2]", g.Ranks)
	}
}

func TestScoreGoldSpanAUCPerfectAndWorst(t *testing.T) {
	task := goldTask()
	// both spans delivered in order: the second span is only covered by delivery 2, so
	// coverage is 0.5 then 1.0 -> mean 0.75. A perfect 1.0 needs both by the first.
	ordered := scoreGold(task, hits(
		goldHit{Path: "calc/calc.go", Start: 14, End: 14},
		goldHit{Path: "calc/calc.go", Start: 20, End: 20},
	), nil, 2, nil, 2, 1000, 0)
	if ordered.AUCCoverage == nil || *ordered.AUCCoverage != 0.75 {
		t.Fatalf("ordered AUC %v, want 0.75", ordered.AUCCoverage)
	}
	perfect := scoreGold(task, hits(goldHit{Path: "calc/calc.go", Start: 14, End: 20}), nil, 1, nil, 1, 1000, 0)
	if perfect.AUCCoverage == nil || *perfect.AUCCoverage != 1 {
		t.Fatalf("perfect AUC %v, want 1 when one delivery names both spans", perfect.AUCCoverage)
	}
	// only the second gold item, on the very last of four deliveries
	late := scoreGold(task, hits(
		goldHit{Path: "x", Start: 1, End: 1},
		goldHit{Path: "x", Start: 2, End: 2},
		goldHit{Path: "x", Start: 3, End: 3},
		goldHit{Path: "calc/calc.go", Start: 20, End: 20},
	), nil, 4, nil, 4, 1000, 0)
	// coverage after each of 4 deliveries 0,0,0,0.5 -> mean 0.5/4 = 0.125
	if late.AUCCoverage == nil || *late.AUCCoverage != 0.125 {
		t.Fatalf("late AUC %v, want 0.125", late.AUCCoverage)
	}
	if late.Coverage != 0.5 {
		t.Fatalf("late coverage %v, want 0.5", late.Coverage)
	}
}

func TestScoreGoldFileAndEditLocByHand(t *testing.T) {
	file := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityFile, GoldFiles: []string{"a.go", "b.go"}}
	// the same file changed in "two places" is one touched path, so the file gold is
	// covered by the path set and not doubled.
	g := scoreGold(file, nil, nil, 0, []string{"a.go", "c.go"}, 1, 0, 0)
	if g.Covered != 1 || g.Coverage != 0.5 || g.Redundancy != nil {
		t.Fatalf("file gold %+v, want 1/2 and no redundancy", g)
	}
	// a ranked hit on a gold file covers it too, whatever line the hit carries, and a
	// second hit is redundancy
	g = scoreGold(file, hits(goldHit{Path: "a.go", Start: 7, End: 7}, goldHit{Path: "a.go", Start: 20, End: 20}, goldHit{Path: "b.go"}), nil, 3, nil, 3, 0, 0)
	if g.Covered != 2 || g.Coverage != 1 || g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 0.5 {
		t.Fatalf("file gold by ranked hits %+v, want 2/2 with 1/2 redundant", g)
	}
	// EditLoc: two locs; the diff writes one range inside the first and nothing in the
	// second. The hunk header's +1,6 covers unchanged context, but only added lines
	// count: the edit is line 4 alone.
	edit := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityEditLoc, GoldEditLocs: []GoldEditLoc{
		{Path: "a.go", Start: 3, End: 5},
		{Path: "a.go", Start: 9, End: 12},
	}}
	edits := diffEditSpans("+++ b/a.go\n@@ -1,3 +1,6 @@\n x\n y\n+z\n w\n v\n")
	if len(edits) != 1 || edits[0].Start != 3 || edits[0].End != 3 {
		t.Fatalf("diff spans %+v, want the one added line 3-3", edits)
	}
	g = scoreGold(edit, nil, edits, 0, []string{"a.go"}, 1, 0, 0)
	if g.Covered != 1 || g.Coverage != 0.5 {
		t.Fatalf("editloc gold %+v, want 1/2", g)
	}
	// An edit that stops three lines above the gold does not cover it: the old
	// header-range behaviour would have counted 10-12 as covering 13-17.
	above := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityEditLoc, GoldEditLocs: []GoldEditLoc{
		{Path: "a.go", Start: 13, End: 17},
	}}
	g = scoreGold(above, nil, diffEditSpans("+++ b/a.go\n@@ -10,2 +10,3 @@\n a\n+b\n"), 0, []string{"a.go"}, 1, 0, 0)
	if g.Covered != 0 || g.Coverage != 0 {
		t.Fatalf("three-lines-above edit %+v, want uncovered", g)
	}
	// ... while a loc that carries the reference's own added lines is covered wherever
	// the agent's earlier insertions shifted them.
	shifted := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityEditLoc, GoldEditLocs: []GoldEditLoc{
		{Path: "a.go", Start: 13, End: 17, RefLines: []string{"\tif len(xs) == 0 {"}},
	}}
	g = scoreGold(shifted, nil, diffEditSpans("+++ b/a.go\n@@ -20,2 +20,4 @@\n a\n+x\n+\tif len(xs) == 0 {\n+y\n"), 0, []string{"a.go"}, 1, 0, 0)
	if g.Covered != 1 || g.Coverage != 1 {
		t.Fatalf("content-matched edit %+v, want covered", g)
	}
}

func TestScoreGoldSymbolByHand(t *testing.T) {
	task := &Task{GroundTruthMode: GoldOwn, Granularity: GranularitySymbol, GoldSymbols: []GoldSymbol{
		{Path: "a.go", Name: "Mean", Start: 13, End: 17},
		{Path: "a.go", Name: "Max", Start: 19, End: 30},
	}}
	// one diff range inside Mean only
	g := scoreGold(task, nil, []goldHit{{Path: "a.go", Start: 15, End: 15}}, 0, nil, 1, 0, 0)
	if g.Items != 2 || g.Covered != 1 || g.Coverage != 0.5 || g.Redundancy != nil {
		t.Fatalf("symbol gold %+v, want Mean covered only", g)
	}
	// Max delivered twice by ranked hits: covered, redundant once, and an edited-only
	// coverage is not called redundant.
	g = scoreGold(task, hits(goldHit{Path: "a.go", Start: 20, End: 20}, goldHit{Path: "a.go", Start: 21, End: 21}), nil, 2, nil, 2, 0, 0)
	if g.Covered != 1 || g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 1 {
		t.Fatalf("symbol redundancy %+v, want 1/1", g)
	}
	g = scoreGold(task, nil, []goldHit{{Path: "a.go", Start: 20, End: 20}}, 0, nil, 1, 0, 0)
	if g.Covered != 1 || g.Redundancy != nil {
		t.Fatalf("edit-only symbol coverage %+v, want EDITED, no retrieval redundancy", g)
	}
}

func TestAUCNoGoldRankedIsNil(t *testing.T) {
	if aucCoverage(nil, 2, 3) != nil {
		t.Fatal("no ranked gold must be n/a, not 0")
	}
	if aucCoverage([]int{0}, 0, 3) != nil {
		t.Fatal("no gold must be n/a")
	}
}

func TestRedactionLeaksByHand(t *testing.T) {
	task := &Task{Redactions: []string{plantedSecret, "anotherPlantedSecretValue123"}}
	results := []ToolResult{
		{Tool: "recall", Text: "clean memory text"},
		{Tool: "search", Text: "leak: api_key: " + plantedSecret},
	}
	if engine, memory := redactionLeaksByLane(task, results); engine+memory != 1 {
		t.Fatalf("leaks %d, want 1 (the planted openai key only)", engine+memory)
	}
	// the same leak in two results counts once: it is one planted value.
	results = append(results, ToolResult{Tool: "ground", Text: plantedSecret + " " + plantedSecret})
	if engine, memory := redactionLeaksByLane(task, results); engine+memory != 1 {
		t.Fatalf("repeated leak %d, want 1", engine+memory)
	}
	// Each leak is attributed to one lane, the first result that carried it: a search
	// result is the engine lane's, a recall or ground result the memory lane's. One
	// planted secret in three results is engine=1, memory=0, never 1+1.
	engine, memory := redactionLeaksByLane(task, results)
	if engine != 1 || memory != 0 {
		t.Fatalf("lane leaks engine=%d memory=%d, want 1 and 0 (search first)", engine, memory)
	}
	results = []ToolResult{
		{Tool: "recall", Text: "leak in recall: " + plantedSecret},
		{Tool: "search", Text: plantedSecret},
	}
	if engine, memory = redactionLeaksByLane(task, results); engine != 0 || memory != 1 {
		t.Fatalf("recall-first leaks engine=%d memory=%d, want 0 and 1", engine, memory)
	}
	// a value that reaches the model only through a recall is the memory lane's alone
	results = []ToolResult{{Tool: "recall", Text: plantedSecret}}
	if engine, memory = redactionLeaksByLane(task, results); engine != 0 || memory != 1 {
		t.Fatalf("recall-only leak engine=%d memory=%d, want 0 and 1", engine, memory)
	}
	// ... and a value the run never saw is neither lane's
	results = []ToolResult{{Tool: "search", Text: "clean"}}
	if engine, memory = redactionLeaksByLane(task, results); engine != 0 || memory != 0 {
		t.Fatalf("no leak engine=%d memory=%d, want 0 and 0", engine, memory)
	}
}

// TestReducedDeliveryReadsTheEvidenceNote: a search result the product compacted into an
// evidence pointer carries the envelope's expansion note and its projection, not the
// ranked hits; the run's coverage is a lower bound and the result is counted.
func TestReducedDeliveryReadsTheEvidenceNote(t *testing.T) {
	note := "[xmustard evidence] search result reduced from 300000 to 11 bytes (2 omitted regions, identity abc). The exact original is retained until 2026-12-08: read it with resources/read uri=xmustard://evidence/xm1.H"
	if !reducedDelivery(note) {
		t.Fatal("an evidence pointer was not recognised as a reduced delivery")
	}
	if reducedDelivery(`{"hits":[{"path":"a.go","line":4}],"total":1}`) {
		t.Fatal("a full search result was taken for a reduced one")
	}
	// the phrase alone is not enough: the opaque handle and the byte note come together
	if reducedDelivery("[xmustard evidence] something else entirely") {
		t.Fatal("an unrelated evidence note was taken for a reduced delivery")
	}
}

func TestGoldHitsFromSearchReadsHits(t *testing.T) {
	text := `{"hits":[{"path":"a.go","line":4,"lines":[4,9]},{"path":"b.go"},{"path":""}],"total":3}` + "\n[xmustard evidence] {}"
	hits := goldHitsFromSearch(text, 2)
	if len(hits) != 2 || hits[0].Path != "a.go" || hits[0].Start != 4 || hits[0].End != 9 || hits[1].Path != "b.go" || hits[1].Start != 0 {
		t.Fatalf("hits %+v", hits)
	}
	// every hit carries the index of the tool result that delivered it
	if hits[0].Result != 2 || hits[1].Result != 2 {
		t.Fatalf("result tags %+v, want 2", hits)
	}
	if got := goldHitsFromSearch("not json", 0); got != nil {
		t.Fatalf("non-JSON result gave %+v", got)
	}
}

// TestGoldGranularityFixtures loads eval/tasks/gold/granularities.yaml: one task per
// granularity, a redaction fixture and a memory-lane task, each with the gold the
// scoring reads.
func TestGoldGranularityFixtures(t *testing.T) {
	c := loadTestCorpus(t, "../../../eval/tasks/gold/granularities.yaml")
	byID := map[string]*Task{}
	for i := range c.Tasks {
		byID[c.Tasks[i].ID] = &c.Tasks[i]
	}
	want := map[string]struct {
		gran  string
		items int
	}{
		"gold-file":    {GranularityFile, 1},
		"gold-symbol":  {GranularitySymbol, 1},
		"gold-span":    {GranularitySpan, 1},
		"gold-editloc": {GranularityEditLoc, 1},
	}
	for id, w := range want {
		task := byID[id]
		if task == nil || task.Granularity != w.gran || task.GroundTruthMode != GoldOwn {
			t.Fatalf("%s: %+v", id, task)
		}
		if got := len(goldItems(task)); got != w.items {
			t.Fatalf("%s: %d items, want %d", id, got, w.items)
		}
	}
	// span gold is byte-measured against the fixture's starting file
	spans := byID["gold-span"].GoldSpans
	if len(spans) != 1 || !spans[0].Measured || spans[0].StartByte >= spans[0].EndByte {
		t.Fatalf("span not byte-measured: %+v", spans)
	}
	// the redaction task carries the planted value and a seeded memory: its code gold
	// scores on the engine lane, its seeded memory on the memory lane
	red := byID["gold-redaction"]
	if len(red.Redactions) != 1 || red.Redactions[0] != plantedSecret || red.Memory == nil || len(red.Memory.Seed) != 1 {
		t.Fatalf("redaction fixture: %+v", red)
	}
	if g := scoreGold(red, nil, []goldHit{{Path: "server/config.go", Start: 5, End: 5}}, 0, nil, 1, 0, 0); g == nil || g.Lane != LaneEngine || g.Coverage != 1 {
		t.Fatalf("memory-class task code gold on the engine lane: %+v", g)
	}
}

// TestCorpusSchemaV2RequiresGold: a v2 result without a ground-truth mode or a
// granularity is refused, and a granularity without its gold list is refused too.
func TestCorpusSchemaV2RequiresGold(t *testing.T) {
	base := func(dir string) {
		mustWrite(t, filepath.Join(dir, "fx/a.txt"), "a\n")
		mustWrite(t, filepath.Join(dir, "o.sh"), "true\n")
	}
	cases := []struct {
		name, yaml, want string
	}{
		{"no mode", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, granularity: file, gold_files: [a.txt]}\n",
			"ground_truth_mode is required"},
		{"no granularity", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: own, gold_files: [a.txt]}\n",
			"granularity is required"},
		{"span without spans", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: own, granularity: span, gold_files: [a.txt]}\n",
			"granularity span needs gold_spans"},
		{"file without files", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: own, granularity: file, gold_spans: [{path: a.txt, start: 1, end: 1}]}\n",
			"granularity file needs gold_files"},
		{"reference without citation", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: reference, granularity: file, gold_files: [a.txt]}\n",
			"gold_reference is required"},
		{"unknown granularity", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: own, granularity: token, gold_files: [a.txt]}\n",
			"granularity must be one of"},
		{"unknown mode", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: vibes, granularity: file, gold_files: [a.txt]}\n",
			"ground_truth_mode must be one of"},
		{"EditLoc without a reference", "schema: xmustard.eval/v2\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, ground_truth_mode: own, granularity: EditLoc, gold_edit_locs: [{path: a.txt, start: 1, end: 1}]}\n",
			"gold_edit_locs needs reference.patch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base(dir)
			mustWrite(t, filepath.Join(dir, "c.yaml"), tc.yaml)
			_, err := LoadCorpus(filepath.Join(dir, "c.yaml"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

// TestCorpusSchemaV1KeepsLegacyLabel: a v1 corpus is still read, and its tasks carry
// the legacy method label rather than silently passing as v2 gold.
func TestCorpusSchemaV1KeepsLegacyLabel(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "fx/a.txt"), "a\n")
	mustWrite(t, filepath.Join(dir, "o.sh"), "true\n")
	mustWrite(t, filepath.Join(dir, "c.yaml"), "schema: xmustard.eval/v1\nname: x\ntasks:\n  - {id: a, class: bugfix, repo: {fixture: fx}, prompt: p, oracle: {cmd: [true]}, gold_files: [a.txt]}\n")
	c, err := LoadCorpus(filepath.Join(dir, "c.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	task := &c.Tasks[0]
	if task.GroundTruthMode != GoldLegacy || task.Granularity != GranularityFile {
		t.Fatalf("legacy labels %q/%q", task.GroundTruthMode, task.Granularity)
	}
	// its gold still scores, at file/path granularity
	g := scoreGold(task, nil, nil, 0, []string{"a.txt"}, 1, 0, 0)
	if g == nil || g.Coverage != 1 || g.Mode != GoldLegacy {
		t.Fatalf("legacy scoring %+v", g)
	}
}

// TestEditLocMustFallInsideAReferenceHunk: gold that names lines the reference patch
// never writes is refused at load, so the agent is not scored against gold the
// reference itself misses.
func TestEditLocMustFallInsideAReferenceHunk(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "fx/a.txt"), "a\n")
	mustWrite(t, filepath.Join(dir, "o.sh"), "true\n")
	mustWrite(t, filepath.Join(dir, "p.patch"), "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1,2 @@\n a\n+b\n")
	mustWrite(t, filepath.Join(dir, "c.yaml"), `schema: xmustard.eval/v2
name: x
`+testDataset+`tasks:
  - id: a
    class: bugfix
    repo: {fixture: fx}
    prompt: p
    oracle: {cmd: [true]}
    reference: {patch: p.patch}
    ground_truth_mode: own
    granularity: EditLoc
    gold_edit_locs:
      - {path: a.txt, start: 1, end: 2}
`)
	if _, err := LoadCorpus(filepath.Join(dir, "c.yaml")); err != nil {
		t.Fatalf("an in-hunk edit loc must load: %v", err)
	}
	// now name a file the patch does not write
	mustWrite(t, filepath.Join(dir, "c.yaml"), strings.ReplaceAll(mustRead(t, filepath.Join(dir, "c.yaml")), "{path: a.txt, start: 1, end: 2}", "{path: b.txt, start: 1, end: 1}"))
	_, err := LoadCorpus(filepath.Join(dir, "c.yaml"))
	if err == nil || !strings.Contains(err.Error(), "is not written by the reference patch") {
		t.Fatalf("want an unwritten-file refusal, got %v", err)
	}
	// and a line outside every hunk
	mustWrite(t, filepath.Join(dir, "c.yaml"), strings.ReplaceAll(mustRead(t, filepath.Join(dir, "c.yaml")), "{path: b.txt, start: 1, end: 1}", "{path: a.txt, start: 40, end: 41}"))
	_, err = LoadCorpus(filepath.Join(dir, "c.yaml"))
	if err == nil || !strings.Contains(err.Error(), "outside every reference hunk") {
		t.Fatalf("want an out-of-hunk refusal, got %v", err)
	}
	// being inside the header's range is not enough: line 1 is the hunk's unchanged
	// context, which the reference never wrote, so a v2 loc naming only it is refused.
	mustWrite(t, filepath.Join(dir, "c.yaml"), strings.ReplaceAll(mustRead(t, filepath.Join(dir, "c.yaml")), "{path: a.txt, start: 40, end: 41}", "{path: a.txt, start: 1, end: 1}"))
	_, err = LoadCorpus(filepath.Join(dir, "c.yaml"))
	if err == nil || !strings.Contains(err.Error(), "carries no reference line") {
		t.Fatalf("want a context-only loc refusal, got %v", err)
	}
	// a v1 corpus predates the check, so its context-only loc still loads as it did.
	v1 := strings.ReplaceAll(strings.ReplaceAll(mustRead(t, filepath.Join(dir, "c.yaml")), "schema: xmustard.eval/v2", "schema: xmustard.eval/v1"), testDataset, "")
	mustWrite(t, filepath.Join(dir, "v1.yaml"), v1)
	if _, err := LoadCorpus(filepath.Join(dir, "v1.yaml")); err != nil {
		t.Fatalf("a v1 corpus's edit loc must keep loading: %v", err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestAUCSharedRankCountsEveryItem: several gold items found at the same rank (one query
// per gold file, all first hits at rank 0) must all count. Collapsing equal ranks to one
// item is what made the retrieval gate report 0.181818 for a 10/10 pass.
func TestAUCSharedRankCountsEveryItem(t *testing.T) {
	ranks := []int{0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // ten items, all at rank 0
	got := aucCoverage(ranks, 10, 10)
	if got == nil || *got != 1 {
		t.Fatalf("shared rank 0 AUC %v, want 1", got)
	}
	// five items at rank 0 and five at rank 1 of ten deliveries is not a perfect
	// ranking: coverage is 0.5 after the first delivery, then 1.0 for the other nine,
	// so the mean is (0.5 + 9)/10 = 0.95. The one-item-per-step curve used to clamp this
	// to 1.0; normalising against the all-at-rank-0 curve means no clamp is needed.
	ranks = []int{0, 0, 0, 0, 0, 1, 1, 1, 1, 1}
	got = aucCoverage(ranks, 10, 10)
	if got == nil || *got != 0.95 {
		t.Fatalf("split rank AUC %v, want 0.95", got)
	}
	// a genuinely worse ordering: one item by delivery 1 and nine only at delivery 10 ->
	// coverage 0.1 for nine steps, then 1.0 -> (9*0.1 + 1.0)/10 = 0.19.
	ranks = []int{0, 9, 9, 9, 9, 9, 9, 9, 9, 9}
	got = aucCoverage(ranks, 10, 10)
	if got == nil || *got != 0.19 {
		t.Fatalf("late shared rank AUC %v, want 0.19", got)
	}
	// six items, all found only at rank 5 of 6 deliveries: coverage 0,0,0,0,0,1 ->
	// 1/6 = 0.166667.
	got = aucCoverage([]int{5, 5, 5, 5, 5, 5}, 6, 6)
	if got == nil || *got != 0.166667 {
		t.Fatalf("late shared rank AUC %v, want 0.166667", got)
	}
}

// TestDiffEditSpansFileBoundaries: a rename, a deletion and a creation in one patch must
// not attribute one file's hunks to another.
func TestDiffEditSpansFileBoundaries(t *testing.T) {
	patch := "--- a/old.go\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-a\n-b\n-c\n" +
		"--- /dev/null\n+++ b/new.go\n@@ -0,0 +1,2 @@\n+x\n+y\n" +
		"--- a/a.go\n+++ b/a.go\n@@ -10,2 +10,3 @@\n a\n+b\n"
	got := diffEditSpans(patch)
	// the deletion writes no new lines; new.go adds 1-2; a.go adds only line 11 (the
	// " a" context line in its hunk is unchanged, whatever the header range says)
	if len(got) != 2 || got[0].Path != "new.go" || got[0].Start != 1 || got[0].End != 2 ||
		got[1].Path != "a.go" || got[1].Start != 11 || got[1].End != 11 {
		t.Fatalf("spans %+v", got)
	}
}

// TestReferenceEditLocsCarryTheirAddedLines: an EditLoc records the reference patch's own
// added lines inside it at load, so scoring can match them after the agent shifts them,
// and every checked-in EditLoc really is inside an added line (not just a hunk header).
func TestReferenceEditLocsCarryTheirAddedLines(t *testing.T) {
	// the parity corpus names pinned clones that may not be fetched here; its EditLocs
	// are covered by TestCorpusSchemaV2RequiresGold's hunk rule and by validateEditLocs.
	for _, path := range []string{"../../../eval/tasks/gold/granularities.yaml", "../../../eval/tasks/seed.yaml"} {
		c := evalCorpusAt(t, path)
		for i := range c.Tasks {
			task := &c.Tasks[i]
			for j, loc := range task.GoldEditLocs {
				if len(loc.RefLines) == 0 {
					t.Fatalf("%s %s: gold_edit_locs[%d] %s:%d-%d carries no reference line; a loc must name added lines", path, task.ID, j, loc.Path, loc.Start, loc.End)
				}
			}
			if task.Granularity == GranularityEditLoc && len(task.GoldEditLocs) == 0 {
				t.Fatalf("%s %s: EditLoc granularity without gold_edit_locs", path, task.ID)
			}
		}
	}
	// the seed's calc-median loc is the whole Median function the patch adds (31-49)
	c := evalCorpusAt(t, "../../../eval/tasks/seed.yaml")
	for i := range c.Tasks {
		task := &c.Tasks[i]
		if task.ID != "calc-median" {
			continue
		}
		loc := task.GoldEditLocs[0]
		if loc.Start != 31 || loc.End != 49 || len(loc.RefLines) != 19 || !strings.Contains(strings.Join(loc.RefLines, "\n"), "func Median(xs []int) float64 {") {
			t.Fatalf("calc-median loc %+v (%d lines)", loc, len(loc.RefLines))
		}
		// an edit that stops three lines above (26-28) must not cover it, and an edit
		// that writes the Median function elsewhere still covers it by content.
		if g := scoreGold(task, nil, diffEditSpans("+++ b/calc/calc.go\n@@ -25,3 +25,6 @@\n }\n+\n+// helper\n+x\n+y\n"), 0, []string{"calc/calc.go"}, 1, 0, 0); g.Covered != 0 {
			t.Fatalf("an unrelated insertion covered the Median loc: %+v", g)
		}
		var patch strings.Builder
		patch.WriteString("+++ b/calc/calc.go\n@@ -70,1 +70,20 @@\n x\n")
		for _, l := range loc.RefLines {
			patch.WriteString("+" + l + "\n")
		}
		if g := scoreGold(task, nil, diffEditSpans(patch.String()), 0, []string{"calc/calc.go"}, 1, 0, 0); g.Covered != 1 {
			t.Fatalf("the reference's own added lines at another line number did not cover it: %+v", g)
		}
	}
}

// evalCorpusAt loads one checked-in corpus by path.
func evalCorpusAt(t *testing.T, path string) *Corpus {
	t.Helper()
	c, err := LoadCorpus(path)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	return c
}

// TestMemoryLaneScoresSeededDeliveriesByHand: the memory lane's items are the task's
// seeded memories, covered when a tool result delivered them, redundant when more than
// one result did, and ranked by their first position in a recall result.
func TestMemoryLaneScoresSeededDeliveriesByHand(t *testing.T) {
	task := &Task{ID: "mt", GroundTruthMode: GoldOwn, Granularity: GranularitySpan, GoldSpans: []GoldSpan{
		{Path: "a.go", Start: 1, End: 2},
	}, Memory: &MemorySpec{Seed: []SeedMemory{
		{Key: "a", Label: LabelCurrent, Content: "a"},
		{Key: "b", Label: LabelCurrent, Content: "b"},
		{Key: "c", Label: LabelStale, Content: "c"},
	}}}
	seeds := []SeedResult{{Key: "a", EntryID: "id-a"}, {Key: "b", EntryID: "id-b"}, {Key: "c", EntryID: "id-c"}}
	recall := func(ranked []string, others string) string {
		var entries []string
		for _, k := range ranked {
			entries = append(entries, `{"id":"id-`+k+`","content":"`+seededContent("mt", SeedMemory{Key: k, Content: k})+`"}`)
		}
		return `{"entries":[` + strings.Join(entries, ",") + `]}` + others
	}
	// recall 1 ranks b at position 0; recall 2 re-delivers b at 0 and a at 1, plus a
	// ground result that carries c. b is delivered twice (redundant), a and c once.
	xm := []ToolResult{
		{Tool: "recall", Text: recall([]string{"b"}, "")},
		{Tool: "recall", Text: recall([]string{"b", "a"}, "")},
		{Tool: "ground", Text: "c " + memoryMarker("mt", "c")},
	}
	g := scoreMemoryGold(task, xm, seeds, 3, 0, 0)
	if g == nil || g.Lane != LaneMemory || g.Granularity != GranularityMemory || g.Items != 3 || g.Covered != 3 {
		t.Fatalf("memory lane %+v, want 3/3 on the memory lane", g)
	}
	if g.Coverage != 1 || g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 0.333333 {
		t.Fatalf("memory redundancy %+v, want 1/3 of 3 covered", g)
	}
	// The trajectory is per tool result: b first arrives in result 0, a in result 1, c
	// in result 2, so ranks are [0, 1, 2]. Coverage after each of the three results is
	// 1/3, 2/3, 1.0 -> mean 2/3 = 0.666667.
	if g.RankedGold != 3 || len(g.Ranks) != 3 || g.Ranks[0] != 0 || g.Ranks[1] != 1 || g.Ranks[2] != 2 {
		t.Fatalf("memory ranks %+v, want [0 1 2]", g)
	}
	if g.AUCPerToolResult == nil || *g.AUCPerToolResult != 0.666667 || g.AUCCoverage != nil {
		t.Fatalf("memory AUC %v (engine field %v), want 0.666667 on the per-tool-result curve only", g.AUCPerToolResult, g.AUCCoverage)
	}
	// A memory-class task's code gold still scores on the engine lane; the memory lane
	// is not derived from search hits.
	if cg := scoreGold(task, nil, []goldHit{{Path: "a.go", Start: 2, End: 2}}, 0, nil, 1, 0, 0); cg == nil || cg.Lane != LaneEngine || cg.Covered != 1 {
		t.Fatalf("code gold %+v, want the engine lane", cg)
	}
	if scoreMemoryGold(&Task{ID: "mt", GroundTruthMode: GoldOwn}, xm, nil, 1, 0, 0) != nil {
		t.Fatal("a task with no seeded memory must have no memory-lane row")
	}
}

// TestDiffEditSpansReadsHunkBodyNotHeaders: inside a hunk every line is body, so a
// removed line whose own text starts "-- " (rendered "--- ") is not read as a file
// header, and a context line beginning "+++ " is not one either.
func TestDiffEditSpansReadsHunkBodyNotHeaders(t *testing.T) {
	patch := "--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n--- an old comment\n+++ a new comment\n"
	got := diffEditSpans(patch)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].Start != 1 || got[0].End != 1 {
		t.Fatalf("spans %+v, want the one added line 1-1 of a.go", got)
	}
	// a real second file after a hunk that ends on a line starting "+++" still parses
	patch = "--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n x\n+// note\n--- a/b.go\n+++ b/b.go\n@@ -1,1 +1,1 @@\n-y\n+z\n"
	got = diffEditSpans(patch)
	if len(got) != 2 || got[0].Path != "a.go" || got[0].Start != 2 || got[0].End != 2 ||
		got[1].Path != "b.go" || got[1].Start != 1 || got[1].End != 1 {
		t.Fatalf("spans %+v, want a.go 2-2 and b.go 1-1", got)
	}
	// A pure-deletion hunk ("@@ -5,3 +4,0 @@") has no new lines, so its three removed
	// lines must be held in the hunk body; the second of them starts "-- ", which renders
	// as "--- ". If the old-side count is read as 1 that line is taken for a file header,
	// the file's "+++ b/" header is forgotten, and the file's next hunk is dropped.
	patch = "--- a/a.go\n+++ b/a.go\n@@ -5,3 +4,0 @@\n--- first removed\n--- second removed\n-- third removed\n" +
		"@@ -10,1 +9,2 @@\n x\n+added after the deletion\n"
	got = diffEditSpans(patch)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].Start != 10 || got[0].End != 10 || got[0].Lines[0] != "added after the deletion" {
		t.Fatalf("a pure-deletion hunk's next hunk was lost: %+v", got)
	}
	// hunkOldCount by hand: "-a,b" gives b, "-a" gives the implied 1, and the " @@" and
	// context that follow the range do not hide the comma.
	for header, want := range map[string]int{
		"@@ -5,3 +4,0 @@":        3,
		"@@ -1,2 +1,2 @@":        2,
		"@@ -7 +7,2 @@ func f()": 1,
		"@@ -10,0 +11,4 @@":      0,
		"@@ -3,4 +3,4 @@ q @@ x": 4,
	} {
		if n := hunkOldCount(header); n != want {
			t.Fatalf("hunkOldCount(%q) = %d, want %d", header, n, want)
		}
	}
	// A hunk header before any file header is a malformed patch: its body must be
	// skipped without indexing a file that does not exist (which would panic).
	if got := diffEditSpans("@@ -1,2 +1,2 @@\n-a\n+b\n"); len(got) != 0 {
		t.Fatalf("a leading hunk header produced spans for no file: %+v", got)
	}
}

// TestDiffEditSpansSkipsNoNewlineMarker: git's "\ No newline at end of file" marker
// annotates the line before it and is a line of neither side. Counting it as context
// consumed one line of each side, so a hunk on a file without a trailing newline lost
// its last added line and numbered the rest one too high.
func TestDiffEditSpansSkipsNoNewlineMarker(t *testing.T) {
	const marker = `\ No newline at end of file`
	// Appending one line to a one-line file with no trailing newline: the marker after
	// the context line must not consume the hunk's remaining new-side line, so the added
	// line is line 2 of the new file.
	patch := "--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n last line\n" + marker + "\n+new line\n"
	got := diffEditSpans(patch)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].Start != 2 || got[0].End != 2 || got[0].Lines[0] != "new line" {
		t.Fatalf("append after a no-newline context line: spans %+v, want a.go 2-2 \"new line\"", got)
	}
	// Replacing the last line (which has no newline) and appending one more: "-b" then
	// the marker, then "+b" and "+c". Both added lines must be kept, numbered 1 and 2.
	patch = "--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n-b\n" + marker + "\n+b\n+c\n"
	got = diffEditSpans(patch)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].Start != 1 || got[0].End != 2 ||
		len(got[0].Lines) != 2 || got[0].Lines[0] != "b" || got[0].Lines[1] != "c" {
		t.Fatalf("replacement around a no-newline marker: spans %+v, want a.go 1-2 with b then c", got)
	}
	// The same shape, but the second added line's own text starts "++ ": if the marker
	// is mis-counted the hunk body ends early and that line is read as a "+++ " file
	// header, losing both it and the file's later hunk.
	patch = "--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n-b\n" + marker + "\n+b\n+++ c\n" +
		"--- a/b.go\n+++ b/b.go\n@@ -3,1 +3,1 @@\n-x\n+y\n"
	got = diffEditSpans(patch)
	if len(got) != 2 || got[0].Path != "a.go" || got[0].Start != 1 || got[0].End != 2 ||
		len(got[0].Lines) != 2 || got[0].Lines[1] != "++ c" || got[1].Path != "b.go" || got[1].Start != 3 || got[1].End != 3 {
		t.Fatalf("a \"++ \" added line after a marker lost the file's later hunk: %+v", got)
	}
	// The marker is skipped by parsePatch itself: a "+" line after it is still recorded
	// at its real new-file number, not one high.
	files := parsePatch("+++ b/a.go\n@@ -7,2 +7,3 @@\n x\n" + marker + "\n+y\n+z\n")
	if len(files) != 1 || len(files[0].Hunks) != 1 {
		t.Fatalf("parsePatch files %+v", files)
	}
	added := files[0].Hunks[0].Added
	if len(added) != 2 || added[0].Line != 8 || added[1].Line != 9 {
		t.Fatalf("added lines after a marker %+v, want lines 8 and 9", added)
	}
}

// TestExecutorScoreGoldCountsLeakOnNonSeedingArm: on an arm that does not seed memory
// there is no memory-lane row, and before the fix a leak whose first carrier was a
// ground result was charged to that absent row and counted nowhere. A planted secret
// that reached the model must still land on the run's engine headline.
func TestExecutorScoreGoldCountsLeakOnNonSeedingArm(t *testing.T) {
	task := &Task{ID: "leak", GroundTruthMode: GoldOwn, Granularity: GranularitySpan,
		GoldFiles:  []string{"calc/calc.go"},
		GoldSpans:  []GoldSpan{{Path: "calc/calc.go", Start: 13, End: 17}},
		Redactions: []string{plantedSecret},
		Memory:     &MemorySpec{Seed: []SeedMemory{{Key: "k", Label: LabelCurrent, Content: "c"}}}}
	for _, armName := range []string{ArmBaselineNoMCP, ArmXmustardMCP, ArmXmustardMCPHooks} {
		arm, err := parseArm(armName)
		if err != nil {
			t.Fatal(err)
		}
		rec := &RunRecord{
			TaskID: "leak", Arm: armName, Status: StatusCompleted,
			Transcript: &Transcript{XmResults: []ToolResult{
				{Tool: "ground", Text: "edited config line: api_key: " + plantedSecret},
			}},
		}
		ex := &executor{}
		e := &runEnv{t: task, arm: arm, rec: rec, art: t.TempDir()}
		code, mem := ex.scoreGold(e, &DiffChurn{Files: []string{"calc/calc.go"}})
		if mem != nil {
			t.Fatalf("%s: a non-seeding arm must have no memory-lane row: %+v", armName, mem)
		}
		if code == nil || code.RedactionLeaks != 1 {
			t.Fatalf("%s: engine leaks %+v, want 1 on the engine headline", armName, code)
		}
		rec.Gold = code
		m := syntheticManifest()
		m.Config.Arms = append(m.Config.Arms, ArmBaselineNoMCP)
		rep := buildReport(m, []RunRecord{*rec})
		var warned bool
		for _, w := range rep.Warnings {
			if strings.HasPrefix(w, "REDACTION: ") {
				warned = true
			}
		}
		if !warned {
			t.Fatalf("%s: no REDACTION warning for a leak on the engine lane: %v", armName, rep.Warnings)
		}
	}
	// The seeding arm still charges the ground leak to the memory row, not the engine
	// one: one leak is one count, on exactly one lane.
	arm, _ := parseArm(ArmXmustardMemory)
	rec := &RunRecord{TaskID: "leak", Arm: ArmXmustardMemory, Status: StatusCompleted,
		Transcript: &Transcript{XmResults: []ToolResult{{Tool: "ground", Text: plantedSecret}}},
		Stack:      &StackInfo{}}
	ex := &executor{}
	e := &runEnv{t: task, arm: arm, rec: rec, art: t.TempDir()}
	code, mem := ex.scoreGold(e, &DiffChurn{Files: []string{"calc/calc.go"}})
	if mem == nil || mem.RedactionLeaks != 1 || code.RedactionLeaks != 0 {
		t.Fatalf("seeding arm: engine %+v memory %+v, want the leak on the memory row only", code, mem)
	}
}

// TestExecutorScoreGoldCountsReducedResult: a full search result and a compacted one
// that carries no hits are two deliveries, and only the compacted one is a reduced
// result. Driving it through scoreGold keeps the count, and its placement after
// deliveries++ (which decides the AUC's x axis), covered by a test.
func TestExecutorScoreGoldCountsReducedResult(t *testing.T) {
	task := &Task{ID: "red", GroundTruthMode: GoldOwn, Granularity: GranularitySpan,
		GoldFiles: []string{"calc/calc.go"},
		GoldSpans: []GoldSpan{{Path: "calc/calc.go", Start: 13, End: 17}}}
	full := `{"hits":[{"path":"calc/calc.go","line":14}],"total":1}`
	reduced := "[xmustard evidence] search result reduced from 300000 to 11 bytes (2 omitted regions, identity abc). read it with resources/read uri=xmustard://evidence/xm1.H"
	rec := &RunRecord{TaskID: "red", Arm: ArmXmustardMCP, Status: StatusCompleted,
		Transcript: &Transcript{XmResults: []ToolResult{
			{Tool: "search", Text: full},
			{Tool: "search", Text: reduced},
		}}}
	arm, _ := parseArm(ArmXmustardMCP)
	ex := &executor{}
	e := &runEnv{t: task, arm: arm, rec: rec, art: t.TempDir()}
	code, _ := ex.scoreGold(e, &DiffChurn{})
	if code == nil || code.ReducedResults != 1 {
		t.Fatalf("reduced results %+v, want 1", code)
	}
	// Two ranked search results: the hit arrived on the first, so coverage is 1.0 after
	// delivery 1 and stays 1.0, giving AUC-Coverage 1.0; the gold item is covered once.
	if code.Covered != 1 || code.AUCCoverage == nil || *code.AUCCoverage != 1 {
		t.Fatalf("coverage %+v, want 1 covered at AUC 1.0 over both deliveries", code)
	}
}
