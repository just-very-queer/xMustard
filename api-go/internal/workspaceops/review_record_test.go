//go:build review

package workspaceops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/review"
)

// claim is a finding as a reviewer states it, quoting code.
func claim(path, code string) map[string]any {
	return map[string]any{"path": path, "content": "wrong constant", "existing_code": code, "category": "bug", "severity": "high"}
}

// batchOf decodes findings as a findings file holds them (WS-65's decoder).
func batchOf(t testing.TB, fs ...map[string]any) *review.Batch {
	t.Helper()
	raw, err := json.Marshal(fs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := review.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	b.Source.Kind, b.Source.Ref = "findings_file", "findings.json"
	return b
}

func recordReviewOK(t testing.TB, dir, ws string, who ContextActor, sub ReviewSubmission) *ReviewRecordResult {
	t.Helper()
	if sub.BaseRef == "" {
		sub.BaseRef, sub.HeadRef = "main", "HEAD"
	}
	res, err := RecordReview(context.Background(), dir, ws, who, sub)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

var reviewer = ContextActor{ID: "rev-1", Owner: "rev-1", Kind: PrincipalAgent}

// A record binds the change merge approval digests, its findings are anchored against
// that change (WS-65), and its coverage denominator is every file the change touches,
// whatever the reviewer reports.
func TestReviewRecordBindsTheChangeAndEveryChangedFile(t *testing.T) {
	ctx := context.Background()
	dir, ws, _, git := reviewRepo(t)
	secret := "ghp_" + strings.Repeat("aB3dE5", 6)
	res := recordReviewOK(t, dir, ws, reviewer, ReviewSubmission{
		Batches: []*review.Batch{batchOf(t,
			claim("a.go", "func A() int { return 2 }"), // in a.go's hunk, new side
			claim("a.go", "func B() {}"),               // not in a.go: re-filed to b.go, the only file holding it
			claim("a.go", "func A() int { return 1 }"), // deleted: a.go's old side
			map[string]any{"path": "b.go", "category": "Style", "severity": "trivial " + secret, "content": "no doc comment; token " + secret},
		)},
		Coverage: []review.Coverage{{Path: "a.go", Status: govstore.CoverageReviewed}},
	})
	change, err := DiffReviewedChange(ctx, dir, ws, "main", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	rec := res.Record
	if rec.Change.DiffSHA256 != change.DiffSHA256 || rec.Change.Head != git("rev-parse", "HEAD") ||
		rec.Lineage != "main@"+change.MergeBase+":refs/heads/feature" || rec.Author != "rev-1" || rec.AuthorOwner != "rev-1" || rec.Producer != "agent" ||
		len(rec.Sources) != 1 || rec.Sources[0].Ref != "findings.json" || len(rec.Sources[0].SHA256) != 64 || res.Label != ReviewRecordLabel {
		t.Fatalf("record = %+v", rec)
	}
	wantCoverage := []govstore.ReviewCoverage{{Path: "a.go", Status: govstore.CoverageReviewed},
		{Path: "b.go", Status: govstore.CoverageNotReviewed, Reason: govstore.ReasonNotReported}}
	if !slices.Equal(rec.Coverage, wantCoverage) || rec.CoverageRate != 0.5 || rec.TerminalState != govstore.ReviewPartial {
		t.Fatalf("coverage = %+v rate %v state %s", rec.Coverage, rec.CoverageRate, rec.TerminalState)
	}
	f := res.Findings
	type place struct {
		path, side, status, refiled, support string
		start                                int
		commit                               string
	}
	want := []place{
		{"a.go", "new", "exact_new", "", "supported", 3, change.Head},
		{"b.go", "new", "relocated", "a.go", "supported", 3, change.Head},
		{"a.go", "old", "exact_old", "", "supported", 3, change.MergeBase},
		{"b.go", "", "unanchored", "", "unsupported", 0, change.Head},
	}
	for i, w := range want {
		got := place{f[i].Path, f[i].Side, f[i].AnchorStatus, f[i].RefiledFrom, f[i].Support, f[i].StartLine, f[i].Commit}
		if got != w || f[i].Status != govstore.FindingOpen {
			t.Errorf("finding %d = %+v, want %+v", i, got, w)
		}
	}
	if f[0].Checks.InChangedHunk != "yes" || f[0].Checks.SymbolResolved != "unknown" || f[3].AnchorReason != "no_snippet" {
		t.Fatalf("checks %+v, reason %q", f[0].Checks, f[3].AnchorReason)
	}
	// The note quoting the unknown severity is scrubbed as the content is, in the stored
	// finding and in the notes the result echoes.
	if f[3].Category != "style" || f[3].Severity != "low" || len(f[3].Normalized) != 1 || strings.Contains(f[3].Normalized[0], secret) ||
		strings.Contains(strings.Join(res.Normalized, " "), secret) || strings.Contains(f[3].Content, secret) || res.Redactions == nil ||
		res.Counts == nil || res.Counts.Findings != 4 {
		t.Fatalf("normalized %v (%v), content %q, redactions %+v, counts %+v", f[3].Normalized, res.Normalized, f[3].Content,
			res.Redactions, res.Counts)
	}
	shown, err := ShowReviewRecord(ctx, dir, ws, rec.ID)
	if err != nil || shown.Record.ID != rec.ID || len(shown.Findings) != 4 {
		t.Fatalf("show = %+v, %v", shown, err)
	}
	// A record without findings needs no anchoring; it is coverage evidence only.
	bare := recordReviewOK(t, dir, ws, reviewer, ReviewSubmission{Coverage: []review.Coverage{
		{Path: "a.go", Status: govstore.CoverageReviewed}, {Path: "b.go", Status: govstore.CoverageReviewed}}})
	if bare.Record.TerminalState != govstore.ReviewComplete || len(bare.Findings) != 0 || bare.Counts != nil {
		t.Fatalf("a record without findings: %+v", bare)
	}
	fifty := make([]map[string]any, review.MaxFindings)
	for i := range fifty {
		fifty[i] = claim("a.go", "func A() int { return 2 }")
	}
	full := batchOf(t, fifty...)
	for name, sub := range map[string]ReviewSubmission{
		"coverage outside the change":  {Coverage: []review.Coverage{{Path: "z.go", Status: govstore.CoverageReviewed}}},
		"waived is no coverage state":  {Coverage: []review.Coverage{{Path: "a.go", Status: "waived", Reason: "ok"}}},
		"head already in base":         {BaseRef: "feature", HeadRef: "HEAD"},
		"option-shaped ref":            {BaseRef: "--output=/tmp/x", HeadRef: "HEAD"},
		"over 500 findings":            {Batches: slices.Repeat([]*review.Batch{full}, govstore.MaxReviewFindings/review.MaxFindings+1)},
		"a commit with no lineage":     {BaseRef: "main", HeadRef: change.Head},
		"producer human from an agent": {Producer: "human"},
	} {
		if sub.BaseRef == "" {
			sub.BaseRef, sub.HeadRef = "main", "HEAD"
		}
		if _, err := RecordReview(ctx, dir, ws, reviewer, sub); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v, want ErrInvalidInput", name, err)
		}
	}
}

// A later head of the same lineage re-anchors the earlier findings before the new ones
// are compared with them: a finding whose file did not change keeps its lines, one whose
// code moved follows it, one whose code is gone becomes outdated (never deleted), and one
// whose code now occurs twice elsewhere is left where it was. Old-side lines count in the
// merge base, which the lineage's heads share, so they never move.
func TestReviewRecordReanchorsTheLineageLazily(t *testing.T) {
	ctx := context.Background()
	dir, ws, root, git := reviewRepo(t)
	commit := func(files map[string]string) {
		t.Helper()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git("add", ".")
		git("commit", "-q", "-m", "edit")
	}
	aNew, aOld, b := claim("a.go", "func A() int { return 2 }"), claim("a.go", "func A() int { return 1 }"), claim("b.go", "func B() {}")
	first := recordReviewOK(t, dir, ws, reviewer, ReviewSubmission{Batches: []*review.Batch{batchOf(t, aNew, b, aOld)}})
	if r := first.Reanchored; r.Kept+r.Moved+r.Outdated+r.Unresolved != 0 || r.Errors != nil {
		t.Fatalf("a first record moved %+v", r)
	}

	commit(map[string]string{"b.go": "package a\n\n// B does nothing.\nfunc B() {}\n"})
	second := recordReviewOK(t, dir, ws, ContextActor{ID: "rev-2"}, ReviewSubmission{Batches: []*review.Batch{batchOf(t, aNew, b, aOld)}})
	if r := second.Reanchored; r.Kept != 1 || r.Moved != 1 || r.Outdated != 0 || r.Unresolved != 0 {
		t.Fatalf("reanchored = %+v", r)
	}
	for i, d := range []govstore.ReviewDedupe{second.Findings[0].Dedupe, second.Findings[1].Dedupe, second.Findings[2].Dedupe} {
		if d.Result != govstore.DedupeDuplicateOf || d.Of != first.Findings[i].ID {
			t.Errorf("finding %d at the second head: %+v, want a duplicate of %s", i, d, first.Findings[i].ID)
		}
	}

	// b.go loses B; a.go's line moves and now occurs twice, neither at its old line.
	commit(map[string]string{"b.go": "package a\n", "a.go": "package a\n\n// A twice.\nfunc A() int { return 2 }\n\nfunc A() int { return 2 }\n"})
	third := recordReviewOK(t, dir, ws, ContextActor{ID: "rev-3"}, ReviewSubmission{})
	if r := third.Reanchored; r.Kept != 0 || r.Moved != 0 || r.Outdated != 1 || r.Unresolved != 1 {
		t.Fatalf("reanchored at the third head = %+v", r)
	}
	shown, err := ShowReviewRecord(ctx, dir, ws, first.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	head2 := second.Record.Change.Head
	type state struct {
		status, commit string
		start          int
		current        bool
	}
	want := []state{
		{govstore.FindingOpen, head2, 3, false},                        // ambiguous at the third head: left at the second
		{govstore.FindingOutdated, head2, 4, false},                    // B is gone: outdated where it was last seen
		{govstore.FindingOpen, first.Record.Change.MergeBase, 3, true}, // old side: the merge base never moved
	}
	for i, w := range want {
		f := shown.Findings[i]
		if got := (state{f.Status, f.Commit, f.StartLine, f.AnchorCurrent}); got != w {
			t.Errorf("first record's finding %d = %+v, want %+v", i, got, w)
		}
	}
}

// Sibling branches cut from one commit share a merge base, not a line of history. By
// default their lineages differ, since the head's branch is part of the name. In a
// lineage they are made to share, a finding at one branch's head is never re-anchored to
// the other's (its commit is no ancestor of that head), so recording them alternately
// leaves every finding open where it was, and each branch's repeat is a duplicate of its
// own first finding. A shared lineage stays bound to its base ref.
func TestReviewRecordKeepsSiblingBranchesApart(t *testing.T) {
	ctx := context.Background()
	dir, ws, root, git := reviewRepo(t)
	git("checkout", "-q", "-b", "other", "main")
	if err := os.WriteFile(filepath.Join(root, "c.go"), []byte("package a\n\nfunc C() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "sibling")
	mergeBase := git("merge-base", "main", "feature")
	x := ReviewSubmission{BaseRef: "main", HeadRef: "feature", Batches: []*review.Batch{batchOf(t, claim("b.go", "func B() {}"))}}
	y := ReviewSubmission{BaseRef: "main", HeadRef: "other", Batches: []*review.Batch{batchOf(t, claim("c.go", "func C() {}"))}}
	for _, lineage := range []string{"", "shared"} {
		x.Lineage, y.Lineage = lineage, lineage
		var firsts []*ReviewRecordResult
		for round := range 2 {
			for i, sub := range []ReviewSubmission{x, y} {
				res := recordReviewOK(t, dir, ws, reviewer, sub)
				r, d := res.Reanchored, res.Findings[0].Dedupe
				wantLineage, diverged := cmp.Or(lineage, "main@"+mergeBase+":refs/heads/"+sub.HeadRef), 0
				if lineage != "" && (round > 0 || i > 0) {
					diverged = 1 // the sibling's finding
				}
				if res.Record.Lineage != wantLineage || r.Diverged != diverged || r.Kept+r.Moved+r.Outdated+r.Unresolved != 0 {
					t.Fatalf("lineage %q round %d, %s: lineage %s, reanchored %+v", lineage, round, sub.HeadRef, res.Record.Lineage, r)
				}
				if round == 0 {
					firsts = append(firsts, res)
				} else if d.Result != govstore.DedupeDuplicateOf || d.Of != firsts[i].Findings[0].ID {
					t.Fatalf("lineage %q, %s again: %+v, want a duplicate of %s", lineage, sub.HeadRef, d, firsts[i].Findings[0].ID)
				}
			}
		}
		for i, first := range firsts {
			shown, err := ShowReviewRecord(ctx, dir, ws, first.Record.ID)
			if err != nil {
				t.Fatal(err)
			}
			f := shown.Findings[0]
			// y was recorded last, so in the shared lineage only its findings are current.
			current := lineage == "" || i == 1
			if f.Status != govstore.FindingOpen || f.OutdatedAt != "" || f.Commit != first.Record.Change.Head || f.AnchorCurrent != current {
				t.Fatalf("lineage %q: %s's first finding is %+v", lineage, first.Record.Change.Head, f)
			}
		}
	}
	x.BaseRef, x.Lineage = "main~0", "shared"
	if _, err := RecordReview(ctx, dir, ws, reviewer, x); !errors.Is(err, govstore.ErrConflict) {
		t.Fatalf("the shared lineage from another base ref: %v", err)
	}
}

// Triage: the author may not confirm or dismiss; under the owner-distinct policy neither
// may a principal of the author's owner; a distinct confirm corroborates.
func TestReviewTriageKeepsReviewersDistinct(t *testing.T) {
	ctx := context.Background()
	dir, ws, _, _ := reviewRepo(t)
	author := ContextActor{ID: "rev-1", Owner: "team"}
	res := recordReviewOK(t, dir, ws, author, ReviewSubmission{Batches: []*review.Batch{batchOf(t, claim("a.go", "func A() int { return 2 }"))}})
	id := res.Findings[0].ID
	if _, err := TriageReviewFinding(ctx, dir, ws, author, id, "confirm", ""); !errors.Is(err, ErrInvalidInput) ||
		!strings.Contains(err.Error(), "cannot confirm or dismiss") {
		t.Fatalf("the author confirming: %v", err)
	}
	writeTestSettings(t, dir, appSettings{PrincipalDistinctness: DistinctOwner})
	teammate := ContextActor{ID: "rev-2", Owner: "team"}
	if _, err := TriageReviewFinding(ctx, dir, ws, teammate, id, "dismiss", ""); !errors.Is(err, ErrSameOwner) {
		t.Fatalf("a same-owner dismiss under the owner policy: %v", err)
	}
	f, err := TriageReviewFinding(ctx, dir, ws, teammate, id, "fixed", "fixed in 1234")
	if err != nil || f.Status != govstore.FindingFixed || f.Corroborations != 0 {
		t.Fatalf("a same-owner fixed: %+v, %v", f, err)
	}
	f, err = TriageReviewFinding(ctx, dir, ws, ContextActor{ID: "rev-3", Owner: "other"}, id, "confirm", "")
	if err != nil || f.Status != govstore.FindingConfirmed || f.Corroborations != 1 {
		t.Fatalf("a distinct confirm: %+v, %v", f, err)
	}
	if _, err := TriageReviewFinding(ctx, dir, ws, author, "../x", "fixed", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("an unsafe id: %v", err)
	}
}

// A review command runs as a token that resolves, is not presence-only, is scoped to the
// workspace and holds a needed role; with no credentials it is the open-mode identity.
func TestReviewActorFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if a, err := ReviewActor(dir, "ws", "", RoleProposer); err != nil || a.ID != OpenModeIdentity || !a.OpenMode {
		t.Fatalf("open mode: %+v, %v", a, err)
	}
	mint := func(id, role string, scope []string, ident TokenIdentity) string {
		raw, err := MintIdentityToken(dir, id, role, 0, scope, ident)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	agent := mint("agent-1", "agent", nil, TokenIdentity{Owner: "ops"})
	reader := mint("reader-1", RoleReader, nil, TokenIdentity{})
	scoped := mint("scoped-1", "agent", []string{"other"}, TokenIdentity{})
	presence := mint("human-1", RoleHumanApprover, nil, TokenIdentity{Kind: PrincipalHuman, PresenceOnly: true})
	for name, c := range map[string]struct{ raw, want string }{
		"no token":       {"", "needs a valid token"},
		"unknown token":  {"nope", "needs a valid token"},
		"presence-only":  {presence, "presence-only"},
		"another scope":  {scoped, "not scoped"},
		"lacking a role": {reader, "needs the proposer role"},
	} {
		if _, err := ReviewActor(dir, "ws", c.raw, RoleProposer); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if a, err := ReviewActor(dir, "ws", agent, RoleVerifier, RoleHumanApprover); err != nil || a.ID != "agent-1" || a.Owner != "ops" {
		t.Fatalf("an agent token: %+v, %v", a, err)
	}
}

// BenchmarkReviewRecord records 50 findings at a head whose lineage already holds the
// same 50 at an earlier head, over a change of 200 files of 300 lines: 25 of the earlier
// findings' files did not change (kept), 25 gained a line above the finding (searched at
// the new head and moved), and every new finding is then a duplicate. Each iteration's
// earlier record is written, untimed, under a lineage of its own.
func BenchmarkReviewRecord(b *testing.B) {
	dir, ws, root, git := reviewRepo(b)
	body := func(i int, edited, shifted bool) string {
		var s strings.Builder
		if shifted && i%2 == 0 {
			s.WriteString("// shifted\n")
		}
		for j := range 300 {
			fmt.Fprintf(&s, "\tv%03d_%03d := step(%d, %d)\n", i, j, i, j)
			if edited && (j == 100 || j == 200) {
				fmt.Fprintf(&s, "\tcheck%03d_%03d()\n", i, j)
			}
		}
		return s.String()
	}
	commit := func(edited, shifted bool) {
		for i := range 200 {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte(body(i, edited, shifted)), 0o644); err != nil {
				b.Fatal(err)
			}
		}
		git("add", ".")
		git("commit", "-q", "-m", "files")
	}
	git("checkout", "-q", "main")
	commit(false, false)
	git("checkout", "-q", "feature")
	git("rebase", "-q", "main")
	commit(true, false)
	earlier := git("rev-parse", "HEAD")
	commit(true, true)
	var claims []map[string]any
	for i := range 50 {
		claims = append(claims, claim(fmt.Sprintf("f%03d.go", i), fmt.Sprintf("check%03d_100()", i)))
	}
	batch := batchOf(b, claims...)
	var res *ReviewRecordResult
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		sub := ReviewSubmission{BaseRef: "main", HeadRef: earlier, Lineage: fmt.Sprintf("bench-%d", i), Batches: []*review.Batch{batch}}
		b.StopTimer()
		recordReviewOK(b, dir, ws, reviewer, sub)
		b.StartTimer()
		sub.HeadRef = "HEAD"
		var err error
		if res, err = RecordReview(context.Background(), dir, ws, ContextActor{ID: "rev-2"}, sub); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	dups := 0
	for _, f := range res.Findings {
		if f.Dedupe.Result == govstore.DedupeDuplicateOf {
			dups++
		}
	}
	if r := res.Reanchored; r.Kept != 25 || r.Moved != 25 || dups != 50 {
		b.Fatalf("reanchored %+v, %d duplicates", r, dups)
	}
	b.ReportMetric(float64(res.Record.Change.DiffBytes), "diff_bytes")
	b.ReportMetric(float64(res.HeadReads.Bytes), "head_bytes")
}

// commitRepo commits every pending change of the review repository with one message.
func commitRepo(t testing.TB, git func(args ...string) string, msg string) {
	t.Helper()
	git("add", "-A")
	git("commit", "-q", "-m", msg)
}

// looseObjectPath is the loose-object path of one blob at HEAD:path.
func looseObjectPath(t testing.TB, root string, git func(args ...string) string, path string) string {
	t.Helper()
	oid := git("rev-parse", "HEAD:"+path)
	if len(oid) < 3 {
		t.Fatalf("%s: no object id", path)
	}
	return filepath.Join(root, ".git", "objects", oid[:2], oid[2:])
}

// Every changed path appears exactly once in the denominator, and the versioned verdict is
// clean only when the review classified every file as changed and the reviewer reported
// each as reviewed (WS-N10).
func TestReviewRecordClassifiesEveryChangedPathExactlyOnce(t *testing.T) {
	dir, ws, root, git := reviewRepo(t)
	defer func(n int64) { MaxReviewFileBytes = n }(MaxReviewFileBytes)
	// A secret path, a gitlink and an oversized file: each classified before the reviewer
	// is read. The oversized file is ordinary content over a lowered bound, so the test needs
	// no huge fixture.
	writeRepoFile(t, root, ".env", "TOKEN=hunter2\n")
	writeRepoFile(t, root, "big.go", "package a\n\nvar Big = \""+strings.Repeat("x", 64)+"\"\n")
	commitRepo(t, git, "a secret path and an oversized file")
	// A gitlink enters the index directly (there is no working-tree path to add) and is
	// committed as is, without `git add -A` dropping it.
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",sub")
	git("commit", "-q", "-m", "a submodule")
	MaxReviewFileBytes = 50

	// The reviewer reports every path as reviewed, claiming a clean review.
	res := recordReviewOK(t, dir, ws, reviewer, ReviewSubmission{Coverage: []review.Coverage{
		{Path: "a.go", Status: govstore.CoverageReviewed},
		{Path: "b.go", Status: govstore.CoverageReviewed},
		{Path: "big.go", Status: govstore.CoverageReviewed},
		{Path: ".env", Status: govstore.CoverageReviewed},
		{Path: "sub", Status: govstore.CoverageReviewed},
	}})
	rec := res.Record
	seen := map[string]int{}
	for _, c := range rec.Coverage {
		seen[c.Path]++
	}
	for p, n := range seen {
		if n != 1 {
			t.Errorf("%s appears %d times in the denominator", p, n)
		}
	}
	if len(rec.Coverage) != 5 || len(seen) != 5 {
		t.Fatalf("coverage %+v", rec.Coverage)
	}
	want := map[string]string{"a.go": "reviewed", "b.go": "reviewed", "big.go": govstore.ReasonOversized, ".env": govstore.ReasonExcluded, "sub": govstore.ReasonExcluded}
	for _, c := range rec.Coverage {
		if c.Status == govstore.CoverageReviewed {
			if want[c.Path] != "reviewed" {
				t.Errorf("%s is reviewed, want not_reviewed(%s)", c.Path, want[c.Path])
			}
			continue
		}
		if c.Status != govstore.CoverageNotReviewed || c.Reason != want[c.Path] {
			t.Errorf("%s = %s(%s), want not_reviewed(%s)", c.Path, c.Status, c.Reason, want[c.Path])
		}
		// The reviewer's claim is kept apart, never replacing the classification.
		if c.DeclaredStatus != govstore.CoverageReviewed {
			t.Errorf("%s declared %q, want the reviewer's reviewed", c.Path, c.DeclaredStatus)
		}
	}
	if v := rec.VerdictV2; v == nil || v.Verdict != govstore.ReviewVerdictIncomplete || rec.TerminalState == govstore.ReviewComplete {
		t.Fatalf("verdict %+v, terminal state %s", v, rec.TerminalState)
	}
	if v := rec.VerdictV2; len(v.NotReviewed) != 3 {
		t.Fatalf("not_reviewed = %+v", v.NotReviewed)
	}
}

// A deletion is excluded when it is a secret path or a gitlink (the diff that removes a
// .env shows the secret), and only an ordinary deleted file stays changed, reviewable from
// its old side (WS-N10).
func TestClassificationExcludesDeletedSecretsAndGitlinks(t *testing.T) {
	_, _, root, git := reviewRepo(t)
	writeRepoFile(t, root, ".env", "TOKEN=hunter2\n")
	writeRepoFile(t, root, "gone.go", "package a\n")
	commitRepo(t, git, "files that will be deleted")
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",sub")
	git("commit", "-q", "-m", "a submodule")
	from := git("rev-parse", "HEAD")
	git("rm", "-q", ".env", "gone.go")
	git("update-index", "--force-remove", "sub")
	git("commit", "-q", "-m", "delete them")

	changed, err := classifyChangedFiles(context.Background(), root, from, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{".env": govstore.ReasonExcluded, "sub": govstore.ReasonExcluded, "gone.go": govstore.KindChanged}
	if len(changed) != len(want) {
		t.Fatalf("classified %+v", changed)
	}
	for _, c := range changed {
		if c.Kind != want[c.Path] {
			t.Errorf("%s = %s (%s), want %s", c.Path, c.Kind, c.Detail, want[c.Path])
		}
	}
}

// An ordinary deleted file is reviewable from its old side: its classification is changed,
// and it can be reviewed.
func TestClassificationLeavesAnOrdinaryDeletionChanged(t *testing.T) {
	_, _, root, git := reviewRepo(t)
	writeRepoFile(t, root, "gone.go", "package a\n")
	commitRepo(t, git, "a file that will be deleted")
	from := git("rev-parse", "HEAD")
	git("rm", "-q", "gone.go")
	git("commit", "-q", "-m", "delete it")
	changed, err := classifyChangedFiles(context.Background(), root, from, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0].Path != "gone.go" || changed[0].Kind != govstore.KindChanged {
		t.Fatalf("classified %+v", changed)
	}
}

// An unreadable changed file (a corrupt loose object) can never yield a clean record: it is
// classified unreadable, and the corrupt diff that also fails the anchoring surfaces as an
// invalid-input error rather than a clean record (WS-N10's acceptance).
func TestReviewRecordUnreadableFileCannotBeClean(t *testing.T) {
	dir, ws, root, git := reviewRepo(t)
	writeRepoFile(t, root, "broken.go", "package a\n\nvar Broken = 1\n")
	commitRepo(t, git, "a file that will be corrupted")
	obj := looseObjectPath(t, root, git, "broken.go")
	if err := os.Chmod(obj, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obj, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A record cannot be clean; the classification still names the file unreadable before
	// any diff of the corrupt blob is needed.
	changed, err := classifyChangedFiles(context.Background(), root, git("rev-parse", "main"), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range changed {
		if c.Path == "broken.go" {
			found = true
			if c.Kind != govstore.ReasonUnreadable {
				t.Fatalf("broken.go classified %s, want unreadable", c.Kind)
			}
		}
	}
	if !found {
		t.Fatalf("broken.go missing from %+v", changed)
	}
	// The full record now fails on the corrupt diff, never on a clean verdict.
	if _, err := RecordReview(context.Background(), dir, ws, reviewer, ReviewSubmission{Coverage: []review.Coverage{
		{Path: "a.go", Status: govstore.CoverageReviewed}, {Path: "b.go", Status: govstore.CoverageReviewed}, {Path: "broken.go", Status: govstore.CoverageReviewed}}}); err == nil {
		t.Fatal("a corrupt diff produced a record")
	}
}

// An execution failure the caller reports makes the record's verdict failed, whatever the
// reviewer's coverage says, and it is scrubbed like the reviewer's other text.
func TestReviewRecordExecutionFailureIsFailed(t *testing.T) {
	dir, ws, _, _ := reviewRepo(t)
	secret := "ghp_" + strings.Repeat("aB3dE5", 6)
	res := recordReviewOK(t, dir, ws, reviewer, ReviewSubmission{
		Coverage:         []review.Coverage{{Path: "a.go", Status: govstore.CoverageReviewed}, {Path: "b.go", Status: govstore.CoverageReviewed}},
		ExecutionFailure: "the reviewer crashed; token " + secret,
	})
	v := res.Record.VerdictV2
	if v == nil || v.Verdict != govstore.ReviewVerdictFailed || strings.Contains(v.Reason, secret) {
		t.Fatalf("failed record verdict = %+v", v)
	}
	if res.Record.TerminalState != govstore.ReviewComplete { // the legacy state is coverage-only, unchanged
		t.Fatalf("legacy terminal state = %s", res.Record.TerminalState)
	}
}

// Raw changed-file entries are parsed exactly: every record yields one path, and a record
// that cannot be read fails the parse rather than dropping a file from the denominator.
func TestParseChangedEntries(t *testing.T) {
	raw := ":100644 100644 788192 3e7576 M\x00a.go\x00:000000 100644 000000 3e7576 A\x00new.go\x00:100644 000000 788192 000000 D\x00gone.go\x00"
	got, err := parseChangedEntries([]byte(raw))
	if err != nil || len(got) != 3 {
		t.Fatalf("entries = %+v, %v", got, err)
	}
	want := []struct {
		oldMode, newMode, path string
	}{{"100644", "100644", "a.go"}, {"000000", "100644", "new.go"}, {"100644", "000000", "gone.go"}}
	for i, w := range want {
		if got[i].oldMode != w.oldMode || got[i].newMode != w.newMode || got[i].path != w.path {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], w)
		}
	}
	for name, bad := range map[string]string{
		"no colon":       "100644 100644 788192 3e7576 M\x00a.go\x00",
		"no path":        ":100644 100644 788192 3e7576 M",
		"short record":   ":100644 100644 M\x00a.go\x00",
		"unterminated":   ":100644 100644 788192 3e7576 M\x00a.go",
		"trailing colon": "x",
	} {
		if _, err := parseChangedEntries([]byte(bad)); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v, want ErrInvalidInput", name, err)
		}
	}
}

// cutRunes never indexes past its string, so a bound at or beyond the length is a no-op
// (the bug this fix closes: a bound equal to len crashed).
func TestCutRunesAtTheBound(t *testing.T) {
	for _, c := range []struct {
		s    string
		n    int
		want string
	}{{"abc", 3, "abc"}, {"abc", 5, "abc"}, {"abc", 0, ""}, {"héllo", 2, "h"}, {"héllo", 3, "hé"}} {
		if got := cutRunes(c.s, c.n); got != c.want {
			t.Errorf("cutRunes(%q, %d) = %q, want %q", c.s, c.n, got, c.want)
		}
	}
}
