package workspaceops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setSemanticEnv sets the lane's operator environment for one test, clearing every knob
// it does not name so an inherited value cannot opt a test in.
func setSemanticEnv(t *testing.T, values map[string]string) {
	t.Helper()
	for _, name := range []string{SemanticEnabledEnv, SemanticProviderEnv, SemanticFixtureEnv,
		SemanticQuestionIDEnv, SemanticProviderKeyEnv} {
		t.Setenv(name, values[name])
	}
}

// recordFixture writes a recording outside the workspace and returns its path.
func recordFixture(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "intent-fixture.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A recorded fixture in force reaches the core as flags, and its absence holds the lane
// with the deterministic hits untouched.
func TestIntentSearchSendsTheFixtureOnlyWhenEnabled(t *testing.T) {
	ws := "wsSemanticFlags"
	dir := seedFeedbackWorkspace(t, ws)
	useFeedbackRecorder(t, feedbackMaxPendingPaths)
	argsFile := fakeSearchCore(t, searchPageBody)
	if _, err := RecordSemanticNotice(dir); err != nil {
		t.Fatal(err)
	}
	fixture := recordFixture(t, `{"behavior":{"file:store/retry.go":0.9}}`)
	setSemanticEnv(t, map[string]string{
		SemanticEnabledEnv:    "1",
		SemanticFixtureEnv:    fixture,
		SemanticQuestionIDEnv: "behavior",
	})

	raw, err := WorkspaceSearchPage(context.Background(), dir, ws, SearchRequest{Query: "retry", Mode: SearchModeIntent, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"--mode=intent", "--intent-fixture=" + fixture, "--intent-question=behavior"} {
		if !strings.Contains(string(args), want+"\n") {
			t.Fatalf("enabled intent must send %q, got %q", want, args)
		}
	}
	if strings.Contains(string(raw), "semantic_unavailable") {
		t.Fatalf("an enabled lane must not add the held degradation: %s", raw)
	}
}

// Every disabled/error precondition holds the lane, sends no fixture flag, and preserves
// the deterministic hits with the one closed degradation.
func TestIntentSearchHoldsEveryDisabledPathIdentically(t *testing.T) {
	fixture := recordFixture(t, `{"behavior":{"file:store/retry.go":0.9}}`)
	for _, tc := range []struct {
		name string
		env  map[string]string
		// notice is the acknowledgement version recorded, "" for none.
		notice string
		want   string
	}{
		{"off", map[string]string{SemanticFixtureEnv: fixture}, SemanticNoticeVersion, "disabled"},
		{"no notice", map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: fixture}, "", "notice"},
		{"stale notice", map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: fixture}, "n33-0", "notice"},
		{"no fixture", map[string]string{SemanticEnabledEnv: "1"}, SemanticNoticeVersion, "fixture"},
		{"typesafe no key", map[string]string{SemanticEnabledEnv: "1", SemanticProviderEnv: "typesafe", SemanticProviderKeyEnv: ""}, SemanticNoticeVersion, "key_missing"},
		{"typesafe with key", map[string]string{SemanticEnabledEnv: "1", SemanticProviderEnv: "typesafe", SemanticProviderKeyEnv: "sk-test"}, SemanticNoticeVersion, "provider_unimplemented"},
		{"unknown provider", map[string]string{SemanticEnabledEnv: "1", SemanticProviderEnv: "other"}, SemanticNoticeVersion, "provider_unknown"},
		{"invalid fixture", map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: recordFixture(t, `{"behavior":{"file:a":1.4}}`)}, SemanticNoticeVersion, "fixture_invalid"},
		{"missing question", map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: recordFixture(t, `{"other":{"file:a":0.5}}`), SemanticQuestionIDEnv: "behavior"}, SemanticNoticeVersion, "fixture_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := "wsSemanticHeld"
			dir := seedFeedbackWorkspace(t, ws)
			useFeedbackRecorder(t, feedbackMaxPendingPaths)
			argsFile := fakeSearchCore(t, searchPageBody)
			if tc.notice == SemanticNoticeVersion {
				if _, err := RecordSemanticNotice(dir); err != nil {
					t.Fatal(err)
				}
			} else if tc.notice != "" {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(semanticNoticeFile(dir), []byte(`{"version":"`+tc.notice+`","acknowledged_at":"t"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			setSemanticEnv(t, tc.env)

			plan := resolveSemanticIntentPlan("", tc.notice == SemanticNoticeVersion, os.Getenv)
			if plan.Enabled || plan.Held != tc.want {
				t.Fatalf("plan: enabled=%v held=%q, want held %q", plan.Enabled, plan.Held, tc.want)
			}
			raw, err := WorkspaceSearchPage(context.Background(), dir, ws, SearchRequest{Query: "retry", Mode: SearchModeIntent, Limit: 3})
			if err != nil {
				t.Fatal(err)
			}
			args, _ := os.ReadFile(argsFile)
			if strings.Contains(string(args), "--intent-fixture=") {
				t.Fatalf("a held lane sent a fixture: %q", args)
			}
			var page struct {
				Hits         []json.RawMessage `json:"hits"`
				Degradations []string          `json:"degradations"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Hits) != 3 {
				t.Fatalf("a held lane must keep the deterministic hits, got %d: %s", len(page.Hits), raw)
			}
			found := false
			for _, d := range page.Degradations {
				if d == "semantic_unavailable" {
					found = true
				}
				if strings.HasPrefix(d, "semantic_") && d != "semantic_unavailable" {
					t.Fatalf("unexpected semantic degradation %q", d)
				}
			}
			if !found {
				t.Fatalf("a held lane must name semantic_unavailable: %s", raw)
			}
		})
	}
}

// A fixture a repository controls is never read: the lane holds even with the switch and
// the notice in force.
func TestIntentSearchRefusesAFixtureInsideTheWorkspace(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	fixture := filepath.Join(root, "intent-fixture.json")
	if err := os.WriteFile(fixture, []byte(`{"behavior":{"file:a":0.9}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setSemanticEnv(t, map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: fixture, SemanticQuestionIDEnv: "behavior"})
	plan := resolveSemanticIntentPlan(root, true, os.Getenv)
	if plan.Enabled || plan.Held != "fixture_in_repo" {
		t.Fatalf("a fixture inside the workspace must hold the lane: %+v", plan)
	}
	_ = dir
}

// The token binds a cursor to the fixture and question, and is empty without a provider.
func TestIntentRankingTokenFollowsTheFixture(t *testing.T) {
	dir := t.TempDir()
	if _, err := RecordSemanticNotice(dir); err != nil {
		t.Fatal(err)
	}
	fixture := recordFixture(t, `{"behavior":{"file:a":0.9}}`)
	setSemanticEnv(t, map[string]string{
		SemanticEnabledEnv:    "1",
		SemanticFixtureEnv:    fixture,
		SemanticQuestionIDEnv: "behavior",
	})
	first := SemanticRankingToken(dir, SearchModeIntent)
	if first == "" {
		t.Fatal("an enabled lane must sign its ranking")
	}
	// another fixture's recording is another ranking
	other := recordFixture(t, `{"behavior":{"file:b":0.2}}`)
	t.Setenv(SemanticFixtureEnv, other)
	if second := SemanticRankingToken(dir, SearchModeIntent); second == first || second == "" {
		t.Fatalf("a changed fixture must change the token: %q then %q", first, second)
	}
	// a hybrid page never carries it
	if got := SemanticRankingToken(dir, SearchModeHybrid); got != "" {
		t.Fatalf("hybrid must carry no semantic token, got %q", got)
	}
	// and with the switch off it is empty even for intent
	t.Setenv(SemanticEnabledEnv, "")
	if got := SemanticRankingToken(dir, SearchModeIntent); got != "" {
		t.Fatalf("a disabled lane must carry no token, got %q", got)
	}
}

// A cursor signed under one fixture is refused by a search that resolves another.
func TestIntentCursorIsBoundToTheFixture(t *testing.T) {
	ws := "wsSemanticCursor"
	dir := seedFeedbackWorkspace(t, ws)
	useFeedbackRecorder(t, feedbackMaxPendingPaths)
	if _, err := RecordSemanticNotice(dir); err != nil {
		t.Fatal(err)
	}
	fixture := recordFixture(t, `{"behavior":{"file:a":0.9}}`)
	setSemanticEnv(t, map[string]string{SemanticEnabledEnv: "1", SemanticFixtureEnv: fixture, SemanticQuestionIDEnv: "behavior"})
	token := SemanticRankingToken(dir, SearchModeIntent)
	cursor := encodeSearchCursor(3, SearchRequest{Query: "retry", Mode: SearchModeIntent, SemanticToken: token}.rankingKey(ws))
	if _, err := decodeSearchCursor(cursor, SearchRequest{Query: "retry", Mode: SearchModeIntent, SemanticToken: ""}.rankingKey(ws)); !IsInvalidInput(err) {
		t.Fatalf("an intent cursor must not continue a held lane: %v", err)
	}
	if off, err := decodeSearchCursor(cursor, SearchRequest{Query: "retry", Mode: SearchModeIntent, SemanticToken: token}.rankingKey(ws)); err != nil || off != 3 {
		t.Fatalf("the same lane must accept its cursor: %v %d", err, off)
	}
}

// The notice record is versioned, private, and cleared by disable.
func TestSemanticNoticeIsVersionedAndPrivate(t *testing.T) {
	dir := t.TempDir()
	if ReadSemanticNotice(dir) != nil {
		t.Fatal("an unacknowledged store must read as none")
	}
	record, err := RecordSemanticNotice(dir)
	if err != nil {
		t.Fatal(err)
	}
	if record.Version != SemanticNoticeVersion || record.AcknowledgedAt == "" {
		t.Fatalf("record: %+v", record)
	}
	info, err := os.Stat(semanticNoticeFile(dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("notice record mode %v, want 0600", info.Mode().Perm())
	}
	if err := ClearSemanticNotice(dir); err != nil {
		t.Fatal(err)
	}
	if ReadSemanticNotice(dir) != nil {
		t.Fatal("a cleared notice must read as none")
	}
	// a corrupt record is not an acknowledgement
	if err := os.WriteFile(semanticNoticeFile(dir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ReadSemanticNotice(dir) != nil {
		t.Fatal("a corrupt record must not acknowledge")
	}
}
