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

func goldTask() *Task {
	return &Task{ID: "g", GroundTruthMode: GoldOwn, Granularity: GranularitySpan,
		GoldFiles: []string{"calc/calc.go"}, GoldSpans: []GoldSpan{
			{Path: "calc/calc.go", Start: 13, End: 17, StartByte: 100, EndByte: 200, Measured: true},
			{Path: "calc/calc.go", Start: 19, End: 30, StartByte: 200, EndByte: 400, Measured: true},
		}}
}

func TestScoreGoldSpanCoverageAndAUCByHand(t *testing.T) {
	task := goldTask()
	// Deliveries: rank 0 hits nothing gold; rank 1 hits the second span; rank 2 hits the
	// first span; rank 3 hits the second again (redundant).
	delivered := []goldHit{
		{Path: "other.go", Start: 1, End: 2},
		{Path: "calc/calc.go", Start: 25, End: 25},
		{Path: "calc/calc.go", Start: 14, End: 14},
		{Path: "calc/calc.go", Start: 20, End: 20},
	}
	g := scoreGold(task, delivered, nil, nil, 4, 2000, 4000)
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
	// gold=2 and 4 deliveries, the coverage curve after each delivery is 0, 0.5, 1.0,
	// 1.0 -> area 2.5/4. The best curve is 0.5, 1.0, 1.0, 1.0 -> 3.5/4. So AUC is
	// (2.5/4)/(3.5/4) = 2.5/3.5 = 0.714286.
	if g.AUCCoverage == nil || *g.AUCCoverage != 0.714286 {
		t.Fatalf("AUC %v, want 0.714286", g.AUCCoverage)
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
	// both spans first, in order: perfect ranking -> 1.0
	perfect := scoreGold(task, []goldHit{
		{Path: "calc/calc.go", Start: 14, End: 14},
		{Path: "calc/calc.go", Start: 20, End: 20},
	}, nil, nil, 2, 1000, 0)
	if perfect.AUCCoverage == nil || *perfect.AUCCoverage != 1 {
		t.Fatalf("perfect AUC %v, want 1", perfect.AUCCoverage)
	}
	// only the second gold item, on the very last of four deliveries
	late := scoreGold(task, []goldHit{
		{Path: "x", Start: 1, End: 1},
		{Path: "x", Start: 2, End: 2},
		{Path: "x", Start: 3, End: 3},
		{Path: "calc/calc.go", Start: 20, End: 20},
	}, nil, nil, 4, 1000, 0)
	// coverage curve 0,0,0,0.5 -> 0.5/4; best 0.5,1,1,1 -> 3.5/4; AUC 0.5/3.5 = 0.142857
	if late.AUCCoverage == nil || *late.AUCCoverage != 0.142857 {
		t.Fatalf("late AUC %v, want 0.142857", late.AUCCoverage)
	}
	if late.Coverage != 0.5 {
		t.Fatalf("late coverage %v, want 0.5", late.Coverage)
	}
}

func TestScoreGoldFileAndEditLocByHand(t *testing.T) {
	file := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityFile, GoldFiles: []string{"a.go", "b.go"}}
	// the same file changed in "two places" is one touched path, so the file gold is
	// covered by the path set and not doubled.
	g := scoreGold(file, nil, nil, []string{"a.go", "c.go"}, 1, 0, 0)
	if g.Covered != 1 || g.Coverage != 0.5 || g.Redundancy != nil {
		t.Fatalf("file gold %+v, want 1/2 and no redundancy", g)
	}
	// a ranked hit on a gold file covers it too, whatever line the hit carries, and a
	// second hit is redundancy
	g = scoreGold(file, []goldHit{{Path: "a.go", Start: 7, End: 7}, {Path: "a.go", Start: 20, End: 20}, {Path: "b.go"}}, nil, nil, 1, 0, 0)
	if g.Covered != 2 || g.Coverage != 1 || g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 0.5 {
		t.Fatalf("file gold by ranked hits %+v, want 2/2 with 1/2 redundant", g)
	}
	// EditLoc: two locs; the diff writes one range covering the first and touching the
	// second's first line only.
	edit := &Task{GroundTruthMode: GoldOwn, Granularity: GranularityEditLoc, GoldEditLocs: []GoldEditLoc{
		{Path: "a.go", Start: 3, End: 5},
		{Path: "a.go", Start: 9, End: 12},
	}}
	edits := diffEditSpans("+++ b/a.go\n@@ -1,3 +1,6 @@\n x\n")
	if len(edits) != 1 || edits[0].Start != 1 || edits[0].End != 6 {
		t.Fatalf("diff spans %+v", edits)
	}
	g = scoreGold(edit, nil, edits, []string{"a.go"}, 1, 0, 0)
	if g.Covered != 1 || g.Coverage != 0.5 {
		t.Fatalf("editloc gold %+v, want 1/2", g)
	}
}

func TestScoreGoldSymbolByHand(t *testing.T) {
	task := &Task{GroundTruthMode: GoldOwn, Granularity: GranularitySymbol, GoldSymbols: []GoldSymbol{
		{Path: "a.go", Name: "Mean", Start: 13, End: 17},
		{Path: "a.go", Name: "Max", Start: 19, End: 30},
	}}
	// one diff range inside Mean only
	g := scoreGold(task, nil, []goldHit{{Path: "a.go", Start: 15, End: 15}}, nil, 1, 0, 0)
	if g.Items != 2 || g.Covered != 1 || g.Coverage != 0.5 || g.Redundancy != nil {
		t.Fatalf("symbol gold %+v, want Mean covered only", g)
	}
	// Max delivered twice by ranked hits: covered, redundant once, and an edited-only
	// coverage is not called redundant.
	g = scoreGold(task, []goldHit{{Path: "a.go", Start: 20, End: 20}, {Path: "a.go", Start: 21, End: 21}}, nil, nil, 1, 0, 0)
	if g.Covered != 1 || g.Redundant != 1 || g.Redundancy == nil || *g.Redundancy != 1 {
		t.Fatalf("symbol redundancy %+v, want 1/1", g)
	}
	g = scoreGold(task, nil, []goldHit{{Path: "a.go", Start: 20, End: 20}}, nil, 1, 0, 0)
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
	if got := redactionLeaks(task, results); got != 1 {
		t.Fatalf("leaks %d, want 1 (the planted openai key only)", got)
	}
	// the same leak in two results counts once: it is one planted value.
	results = append(results, ToolResult{Tool: "ground", Text: plantedSecret + " " + plantedSecret})
	if got := redactionLeaks(task, results); got != 1 {
		t.Fatalf("repeated leak %d, want 1", got)
	}
}

func TestGoldHitsFromSearchReadsHits(t *testing.T) {
	text := `{"hits":[{"path":"a.go","line":4,"lines":[4,9]},{"path":"b.go"},{"path":""}],"total":3}` + "\n[xmustard evidence] {}"
	hits := goldHitsFromSearch(text)
	if len(hits) != 2 || hits[0].Path != "a.go" || hits[0].Start != 4 || hits[0].End != 9 || hits[1].Path != "b.go" || hits[1].Start != 0 {
		t.Fatalf("hits %+v", hits)
	}
	if got := goldHitsFromSearch("not json"); got != nil {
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
	// the redaction task carries the planted value and a memory-lane class
	red := byID["gold-redaction"]
	if len(red.Redactions) != 1 || red.Redactions[0] != plantedSecret || red.Lane() != LaneMemory {
		t.Fatalf("redaction fixture: %+v", red)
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
	g := scoreGold(task, nil, nil, []string{"a.txt"}, 1, 0, 0)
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
tasks:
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
	// five items at rank 0 and five at rank 1 dominate the ideal curve (which adds one
	// item per step), so the score clamps at 1.0 rather than exceeding it.
	ranks = []int{0, 0, 0, 0, 0, 1, 1, 1, 1, 1}
	got = aucCoverage(ranks, 10, 10)
	if got == nil || *got != 1 {
		t.Fatalf("split rank AUC %v, want 1 (dominates the ideal curve)", got)
	}
	// a genuinely worse ordering still scores below 1: ten items, only the first found
	// by delivery 1 and the rest only at delivery 10.
	ranks = []int{0, 9, 9, 9, 9, 9, 9, 9, 9, 9}
	got = aucCoverage(ranks, 10, 10)
	// coverage per step 0.1, then 1.0 for nine steps -> area (0.1 + 9)/10 = 0.91;
	// best 0.55 -> 0.91/0.55 = 1.65 -> clamps too, so use a case that cannot exceed:
	// six items, all found only at rank 5 of 6 deliveries. Coverage per step is
	// 0,0,0,0,0,1 -> area 1/6. The best curve adds one item per step:
	// 1/6+2/6+3/6+4/6+5/6+6/6 = 21/6, /6 = 7/12. AUC = (1/6)/(7/12) = 2/7 = 0.285714.
	got = aucCoverage([]int{5, 5, 5, 5, 5, 5}, 6, 6)
	if got == nil || *got != 0.285714 {
		t.Fatalf("late shared rank AUC %v, want 0.285714", got)
	}
}

// TestDiffEditSpansFileBoundaries: a rename, a deletion and a creation in one patch must
// not attribute one file's hunks to another.
func TestDiffEditSpansFileBoundaries(t *testing.T) {
	patch := "--- a/old.go\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-a\n-b\n-c\n" +
		"--- /dev/null\n+++ b/new.go\n@@ -0,0 +1,2 @@\n+x\n+y\n" +
		"--- a/a.go\n+++ b/a.go\n@@ -10,2 +10,3 @@\n a\n+b\n"
	got := diffEditSpans(patch)
	// the deletion writes no new lines; new.go writes 1-2; a.go writes 10-12
	if len(got) != 2 || got[0].Path != "new.go" || got[0].Start != 1 || got[0].End != 2 ||
		got[1].Path != "a.go" || got[1].Start != 10 || got[1].End != 12 {
		t.Fatalf("spans %+v", got)
	}
}
