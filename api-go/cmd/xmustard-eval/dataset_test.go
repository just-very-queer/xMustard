package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// WS-N31 acceptance, one behaviour each:
//
//   - an unversioned new result is refused (a `run` on a corpus without a dataset
//     version writes nothing);
//   - an old result stays readable, labelled unversioned/unknown, and excluded from
//     direct comparison;
//   - a stale dataset is labelled stale by date;
//   - an outside-window result is flagged, not silently compared;
//   - a versioned, current, in-window result with a passed contamination check is
//     comparable.

func datasetCorpusYAML(dataset string) string {
	return `schema: xmustard.eval/v1
name: ds
` + dataset + `tasks:
  - id: a
    class: bugfix
    repo: {fixture: fx}
    prompt: p
    oracle: {cmd: [true]}
`
}

func writeDatasetCorpus(t *testing.T, dataset string) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "fx/a.txt"), "a\n")
	path := filepath.Join(dir, "c.yaml")
	mustWrite(t, path, datasetCorpusYAML(dataset))
	return path
}

// TestRunRefusesAnUnversionedResult: the executor refuses before any run or output,
// so a new result cannot be recorded without a dataset version.
func TestRunRefusesAnUnversionedResult(t *testing.T) {
	for _, tc := range []struct{ name, dataset string }{
		{"no dataset block", ""},
		{"no version", "dataset:\n  name: LongMemEval\n  commit: 1111111111111111111111111111111111111111\n"},
		{"no commit", "dataset:\n  name: LongMemEval\n  version: v1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeDatasetCorpus(t, tc.dataset)
			c := loadTestCorpus(t, path)
			out := filepath.Join(t.TempDir(), "out")
			// `run`'s own prepare refuses first, before Execute is reached.
			raw := &RunConfig{Driver: "fake:claude", Containment: ContainNone}
			if perr := raw.prepare(c, out); perr == nil || !strings.Contains(perr.Error(), "names no dataset version") {
				t.Fatalf("prepare: %v", perr)
			}
			// Execute refuses too, so a caller that skips prepare cannot record one. The
			// refusal comes first in Execute: no output directory and no temp work root
			// is created before it.
			cfg := &RunConfig{Driver: "claude", Fake: true, Containment: ContainNone, outDir: out}
			_, err := Execute(context.Background(), cfg, c)
			if err == nil || !strings.Contains(err.Error(), "refusing to record an unversioned result") {
				t.Fatalf("want a refusal, got %v", err)
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Fatalf("a refused run created the output directory %s", out)
			}
			if cfg.workRoot != "" {
				t.Fatalf("a refused run created a temp work root %s", cfg.workRoot)
			}
			if _, statErr := os.Stat(filepath.Join(out, "eval.json")); !os.IsNotExist(statErr) {
				t.Fatal("a refused run wrote eval.json")
			}
		})
	}
}

// TestLegacyResultStaysReadableAsUnversioned: an eval.json written before the dataset
// block rebuilds a report whose numbers are preserved, the result labelled
// unversioned/unknown and excluded from direct comparison, without a refusal.
func TestLegacyResultStaysReadableAsUnversioned(t *testing.T) {
	m := legacySyntheticManifest()
	dir := t.TempDir()
	if err := writeJSONFile(filepath.Join(dir, "eval.json"), m); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	for _, r := range syntheticRecords() {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	mustWrite(t, filepath.Join(dir, "runs.jsonl"), buf.String())
	rep, err := writeReport(dir)
	if err != nil {
		t.Fatalf("a legacy result must stay readable: %v", err)
	}
	if rep.Dataset.Freshness != FreshnessUnversioned || rep.Dataset.DirectComparisonAllowed {
		t.Fatalf("legacy dataset %+v", rep.Dataset)
	}
	if !hasWarning(rep, "unversioned/unknown") || !hasWarning(rep, "must not be compared directly") {
		t.Fatalf("warnings %v", rep.Warnings)
	}
	// the numbers are still there: the resolve rates did not change
	if len(rep.ArmSummaries) == 0 || rep.ArmSummaries[0].Completed == 0 {
		t.Fatalf("legacy numbers were dropped: %+v", rep.ArmSummaries)
	}
}

// TestStaleDatasetIsLabelledByDate: a dataset documented stale is labelled stale with a
// structural date and its basis, and its numbers are not compared directly.
func TestStaleDatasetIsLabelledByDate(t *testing.T) {
	m := syntheticManifest()
	m.Dataset.Freshness = FreshnessStale
	m.Dataset.FreshnessBasis = "reference implementation last moved 2024-08-13"
	m.Dataset.StaleSince = "2024-08-13"
	rep := buildReport(m, syntheticRecords())
	if rep.Dataset.Freshness != FreshnessStale || rep.Dataset.DirectComparisonAllowed {
		t.Fatalf("stale dataset %+v", rep.Dataset)
	}
	if !hasWarning(rep, "labelled stale since 2024-08-13") || !hasWarning(rep, "2024-08-13") {
		t.Fatalf("warnings %v", rep.Warnings)
	}
	if !strings.Contains(renderMarkdown(rep), "| Freshness | stale (last current 2024-08-13) |") {
		t.Fatalf("markdown does not carry the stale date:\n%s", renderMarkdown(rep))
	}
}

// TestOutsideWindowResultIsFlagged: a result that started before the decontamination
// window is flagged and excluded from direct comparison, not silently compared; an
// in-window result on the same dataset is allowed.
func TestOutsideWindowResultIsFlagged(t *testing.T) {
	m := syntheticManifest()
	m.StartedAt = "2025-06-01T10:00:00Z" // before window_start 2026-01-01
	rep := buildReport(m, syntheticRecords())
	if rep.Dataset.OutsideWindow == nil || !*rep.Dataset.OutsideWindow || rep.Dataset.DirectComparisonAllowed {
		t.Fatalf("outside-window dataset %+v", rep.Dataset)
	}
	if !hasWarning(rep, "outside the decontamination window 2026-01-01..") {
		t.Fatalf("warnings %v", rep.Warnings)
	}
	// the same run placed inside the window is comparable
	m.StartedAt = "2026-06-01T00:00:00Z"
	rep = buildReport(m, syntheticRecords())
	if rep.Dataset.OutsideWindow == nil || *rep.Dataset.OutsideWindow || !rep.Dataset.DirectComparisonAllowed {
		t.Fatalf("in-window dataset %+v", rep.Dataset)
	}
	// a closed window flags a result after it too
	m.StartedAt = "2026-12-01T00:00:00Z"
	m.Dataset.Decontamination.WindowEnd = "2026-09-01"
	if rep := buildReport(m, syntheticRecords()); rep.Dataset.DirectComparisonAllowed || !hasWarning(rep, "outside the decontamination window") {
		t.Fatalf("window-end dataset %+v warnings %v", rep.Dataset, rep.Warnings)
	}
}

// TestUnknownFreshnessAndFailedCheckAreFlagged: an undocumented freshness, a missing
// window and a failed or unrun contamination check each exclude direct comparison.
func TestUnknownFreshnessAndFailedCheckAreFlagged(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(*DatasetProvenance)
		want  string
		allow bool
	}{
		{"current, in-window, passed", func(d *DatasetProvenance) {}, "", true},
		{"no freshness", func(d *DatasetProvenance) { d.Freshness = "" }, "records no freshness", false},
		{"no window", func(d *DatasetProvenance) { d.Decontamination = nil }, "records no decontamination window", false},
		{"check failed", func(d *DatasetProvenance) { d.Decontamination.Check = ContaminationFailed }, "contamination check failed", false},
		{"check not run", func(d *DatasetProvenance) { d.Decontamination.Check = ContaminationNotRun }, "was not run", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := syntheticManifest()
			tc.mut(&m.Dataset)
			rep := buildReport(m, syntheticRecords())
			if rep.Dataset.DirectComparisonAllowed != tc.allow {
				t.Fatalf("allowed %v, want %v (%+v)", rep.Dataset.DirectComparisonAllowed, tc.allow, rep.Dataset)
			}
			if tc.want != "" && !hasWarning(rep, tc.want) {
				t.Fatalf("warnings %v, want %q", rep.Warnings, tc.want)
			}
		})
	}
}

// TestDatasetValidateRefusesIncompleteBlocks: a v2 corpus must state a complete,
// well-formed block; a v1 corpus may omit it, but a malformed one is refused.
func TestDatasetValidateRefusesIncompleteBlocks(t *testing.T) {
	const commit = "1111111111111111111111111111111111111111"
	full := func() DatasetProvenance {
		return DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Freshness: FreshnessCurrent, FreshnessBasis: "",
			Decontamination: &DecontaminationWindow{WindowStart: "2026-01-01", Check: ContaminationPassed}}
	}
	// missing freshness basis for a documented freshness
	if errs := full().validate(true); len(errs) != 1 || !strings.Contains(errs[0].Error(), "freshness_basis is required") {
		t.Fatalf("basis: %v", errs)
	}
	cases := []struct {
		name string
		d    DatasetProvenance
		want string
	}{
		{"absent v2", DatasetProvenance{}, "dataset is required"},
		{"stale needs a date", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Freshness: FreshnessStale, FreshnessBasis: "moved"}, "stale_since is required"},
		{"stale_since date", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Freshness: FreshnessStale, FreshnessBasis: "moved", StaleSince: "Aug 2024"}, "stale_since must be a YYYY-MM-DD"},
		{"stale_since with current", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Freshness: FreshnessCurrent, FreshnessBasis: "here", StaleSince: "2024-08-13"}, "only meaningful with freshness"},
		{"bad commit", DatasetProvenance{Name: "d", Version: "v1", Commit: "abc"}, "full 40-character commit id"},
		{"bad freshness", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Freshness: "fresh"}, "freshness must be one of"},
		{"bad check", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Decontamination: &DecontaminationWindow{WindowStart: "2026-01-01", Check: "maybe"}}, "contamination_check must be one of"},
		{"window needs a start", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Decontamination: &DecontaminationWindow{Check: ContaminationPassed}}, "window_start is required"},
		{"window order", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Decontamination: &DecontaminationWindow{WindowStart: "2026-02-01", WindowEnd: "2026-01-01", Check: ContaminationPassed}}, "must not be before"},
		{"bad date", DatasetProvenance{Name: "d", Version: "v1", Commit: commit, Decontamination: &DecontaminationWindow{WindowStart: "Jan 2026", Check: ContaminationPassed}}, "YYYY-MM-DD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := tc.d.validate(true)
			if len(errs) == 0 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, errs)
			}
		})
	}
	// a well-formed block passes
	d := full()
	d.FreshnessBasis = "maintained here"
	if errs := d.validate(true); len(errs) != 0 {
		t.Fatalf("well-formed block refused: %v", errs)
	}
	// a v1 corpus may omit the block, and the v2 refusal names the dataset version
	empty := DatasetProvenance{}
	if errs := empty.validate(false); len(errs) != 0 {
		t.Fatalf("v1 omitted block refused: %v", errs)
	}
	if errs := empty.validate(true); len(errs) == 0 || !strings.Contains(errs[0].Error(), "dataset is required") {
		t.Fatalf("v2 omission: %v", errs)
	}
}

// TestCorpusResolvesTheDatasetCommit: a corpus that declares no commit records the
// checkout's revision (dirty when the file's bytes differ from it), and a corpus
// outside git stays "unrecorded" and is refused in a v2 corpus.
func TestCorpusResolvesTheDatasetCommit(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "fx/a.txt"), "a\n")
	path := filepath.Join(dir, "c.yaml")
	// no declared commit: the loader resolves the checkout's revision
	block := "dataset:\n  name: d\n  version: v1\n"
	mustWrite(t, path, datasetCorpusYAML(block))
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base"}} {
		if _, err := git(dir, a...); err != nil {
			t.Fatal(err)
		}
	}
	head, _ := git(dir, "rev-parse", "HEAD")
	c := loadTestCorpus(t, path)
	if c.Dataset.Commit != head {
		t.Fatalf("commit %q, want the checkout's HEAD %q", c.Dataset.Commit, head)
	}
	// modify the corpus after the commit: it is dirty against HEAD
	mustWrite(t, path, datasetCorpusYAML(block)+"\n")
	if c := loadTestCorpus(t, path); c.Dataset.Commit != head+commitDirtySuffix {
		t.Fatalf("dirty commit %q", c.Dataset.Commit)
	}
	// outside a git checkout with no declared commit, a v1 corpus loads with
	// "unrecorded" and is not versioned; a v2 corpus refuses for the missing commit
	outside := filepath.Join(t.TempDir(), "plain")
	mustWrite(t, filepath.Join(outside, "fx/a.txt"), "a\n")
	plain := filepath.Join(outside, "c.yaml")
	mustWrite(t, plain, datasetCorpusYAML(block))
	c2 := loadTestCorpus(t, plain)
	if c2.Dataset.Commit != commitUnrecorded || c2.Dataset.Versioned() {
		t.Fatalf("plain corpus commit %q versioned %v", c2.Dataset.Commit, c2.Dataset.Versioned())
	}
	gold := "    ground_truth_mode: own\n    granularity: file\n    gold_files: [a.txt]\n"
	v2 := strings.Replace(datasetCorpusYAML(block), "schema: "+CorpusSchemaV1, "schema: "+CorpusSchemaV2, 1)
	v2 = strings.Replace(v2, "    oracle: {cmd: [true]}\n", "    oracle: {cmd: [true]}\n"+gold, 1)
	mustWrite(t, plain, v2)
	if _, err := LoadCorpus(plain); err == nil || !strings.Contains(err.Error(), "dataset.commit is required") {
		t.Fatalf("v2 corpus with no resolvable commit: %v", err)
	}
	// an omitted block is the refusal a new result gets
	noBlock := strings.Replace(datasetCorpusYAML(""), "schema: "+CorpusSchemaV1, "schema: "+CorpusSchemaV2, 1)
	noBlock = strings.Replace(noBlock, "    oracle: {cmd: [true]}\n", "    oracle: {cmd: [true]}\n"+gold, 1)
	mustWrite(t, plain, noBlock)
	if _, err := LoadCorpus(plain); err == nil || !strings.Contains(err.Error(), "dataset is required") {
		t.Fatalf("v2 corpus with no dataset block: %v", err)
	}
	// a block that declares a commit outside git loads and is versioned: the declared
	// commit is provenance and the corpus digest is the integrity pin
	mustWrite(t, plain, strings.Replace(v2, "  version: v1\n", "  version: v1\n  commit: 2222222222222222222222222222222222222222\n", 1))
	if c3, err := LoadCorpus(plain); err != nil || !c3.Dataset.Versioned() {
		t.Fatalf("v2 corpus with a declared commit: %v", err)
	}
}

// TestShippedCorporaAreVersioned: every corpus this repository ships states a
// well-formed WS-N31 block, and its commit is the revision of the checkout it is read
// from rather than a fixed placeholder, so two revisions of a corpus never compare as
// the same dataset commit. The same corpus copied outside git is refused for the
// missing commit, which is the fail-closed behaviour a non-git export gets.
//
// The parity corpus states no completed contamination check, so it is versioned and
// well formed but flagged: a parity result is kept out of direct comparison until a
// check is recorded (OQ-N31). The two harness fixtures, which claim no parity, are
// comparable.
func TestShippedCorporaAreVersioned(t *testing.T) {
	corpora := []struct {
		name       string
		path       string
		c          *Corpus
		comparable bool
		reason     string
	}{
		{name: "seed.yaml", path: "../../../eval/tasks/seed.yaml", comparable: true},
		{name: "granularities.yaml", path: "../../../eval/tasks/gold/granularities.yaml", comparable: true},
		// the parity corpus's path repositories are not cloned in CI, so load it offline.
		// Its contamination check is not run, so a parity result is flagged, not compared.
		{name: "parity/corpus.yaml", path: parityCorpus, comparable: false,
			reason: "contamination check was not run"},
	}
	for i := range corpora {
		path := corpora[i].path
		if strings.Contains(path, "parity") {
			path = parityOfflineCopy(t, true)
		}
		corpora[i].c = loadTestCorpus(t, path)
	}
	for _, tc := range corpora {
		c, name := tc.c, tc.name
		t.Run(name, func(t *testing.T) {
			if !c.Dataset.Versioned() {
				t.Fatalf("%s dataset %+v", name, c.Dataset)
			}
			if errs := c.Dataset.validate(true); len(errs) != 0 {
				t.Fatalf("%s dataset: %v", name, errs)
			}
			a := assessDataset(c.Dataset, false, "2026-12-07T00:00:00Z", "test")
			if a.DirectComparisonAllowed != tc.comparable {
				t.Fatalf("%s allowed %v, want %v (%+v)", name, a.DirectComparisonAllowed, tc.comparable, a)
			}
			if !tc.comparable && !hasReason(a, tc.reason) {
				t.Fatalf("%s reasons %v, want %q", name, a.NotComparableReasons, tc.reason)
			}
			// the commit is provenance the loader resolved, so the file must not pin it
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if regexp.MustCompile(`(?m)^\s+commit:`).Match(raw) {
				t.Fatalf("%s declares a fixed dataset commit; omit it so the loader records the checkout's revision", name)
			}
		})
	}
	if !corpora[2].c.Dataset.Versioned() {
		t.Fatalf("offline parity copy dataset %+v", corpora[2].c.Dataset)
	}
	// the same corpus outside a git checkout declares no commit, so it is refused
	// rather than run against a fabricated dataset revision
	if _, err := LoadCorpus(parityOfflineCopy(t, false)); err == nil || !strings.Contains(err.Error(), "dataset.commit is required") {
		t.Fatalf("a corpus outside git must be refused for its commit, got %v", err)
	}
}

// TestParityCorpusStatesNoCompletedContaminationCheck: parity results must not be
// compared directly on a contamination basis that was never checked. The corpus has
// been in this public repository since 2026-09-28, so a passing status would rest on
// nothing; the recorded status is not_run until a real check exists.
func TestParityCorpusStatesNoCompletedContaminationCheck(t *testing.T) {
	c := loadTestCorpus(t, parityOfflineCopy(t, true))
	w := c.Dataset.Decontamination
	if w == nil {
		t.Fatal("the parity corpus has no decontamination window")
	}
	if w.Check != ContaminationNotRun {
		t.Fatalf("contamination_check %q, want %q until a check is recorded", w.Check, ContaminationNotRun)
	}
	a := assessDataset(c.Dataset, false, "2026-12-07T00:00:00Z", "test")
	if a.DirectComparisonAllowed || !hasReason(a, "was not run") {
		t.Fatalf("parity assessment %+v", a)
	}
}

// hasReason reports whether the assessment carries a reason containing want.
func hasReason(a DatasetAssessment, want string) bool {
	for _, r := range a.NotComparableReasons {
		if strings.Contains(r, want) {
			return true
		}
	}
	return false
}

// TestSeedCorpusRecordsAVersionedResult: the real Execute path on the seed corpus
// writes a manifest whose dataset block is versioned and whose report allows direct
// comparison, so the shipped corpora satisfy the same gate.
func TestSeedCorpusRecordsAVersionedResult(t *testing.T) {
	c := loadTestCorpus(t, "../../../eval/tasks/seed.yaml")
	if !c.Dataset.Versioned() {
		t.Fatalf("seed corpus dataset %+v", c.Dataset)
	}
	out := filepath.Join(t.TempDir(), "out")
	cfg := prepared(t, &RunConfig{Driver: "fake:claude", Arms: []string{ArmBaselineNoMCP}, Tasks: []string{"calc-mean-fraction"}}, c, out)
	out = cfg.outDir
	rep, err := Execute(context.Background(), cfg, c)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	b, _ := os.ReadFile(filepath.Join(out, "eval.json"))
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if !m.Dataset.Versioned() || m.BenchmarkCodeVersion == "" || m.LegacyManifest {
		t.Fatalf("manifest dataset %+v version %q", m.Dataset, m.BenchmarkCodeVersion)
	}
	if rep.Dataset.Freshness != FreshnessCurrent || !rep.Dataset.DirectComparisonAllowed {
		t.Fatalf("report dataset %+v", rep.Dataset)
	}
	if !strings.Contains(renderMarkdown(rep), "| Dataset | seed |") || !strings.Contains(renderMarkdown(rep), "| Direct comparison allowed | true |") {
		t.Fatal("markdown has no provenance block")
	}
}
