package workspaceops

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func quorumSettings(t *testing.T, dir string) {
	t.Helper()
	require := true
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &require, ContextVerificationThreshold: 2})
}

func recallModes(t *testing.T, res map[string]any) map[string]int {
	t.Helper()
	modes, ok := res["verification_modes"].(map[string]int)
	if !ok {
		t.Fatalf("recall result has no verification_modes count: %v", res)
	}
	return modes
}

// Open mode: with no credentials every caller is one identity, so the default quorum
// (require=true, threshold=2) can never form. A proposal is promoted at once and
// labelled self-asserted.
func TestOpenModeProposalPromotesSelfAsserted(t *testing.T) {
	dir := t.TempDir()
	ws := "wsOpen"
	quorumSettings(t, dir)

	e, err := ProposeContext(dir, ws, ProposeContextRequest{
		Title: "api base", Content: "the api base is /api", Source: "claimed-name", OpenMode: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !e.Promoted || e.Status != "verified" {
		t.Fatalf("open-mode proposal must be promoted, got status=%s promoted=%v", e.Status, e.Promoted)
	}
	if e.VerificationMode != VerificationSelfAssertedOpen {
		t.Fatalf("verification_mode = %q, want %q", e.VerificationMode, VerificationSelfAssertedOpen)
	}
	if e.Source != OpenModeIdentity {
		t.Fatalf("open-mode author must be %q, not a caller-asserted name; got %q", OpenModeIdentity, e.Source)
	}

	res, err := RecallContext(dir, ws, "api base", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := res["entries"].([]ContextEntry)
	if len(got) != 1 || got[0].VerificationMode != VerificationSelfAssertedOpen {
		t.Fatalf("recall must return the self-asserted entry with its mode, got %+v", got)
	}
	if m := recallModes(t, res); m[VerificationSelfAssertedOpen] != 1 || m[VerificationPeer] != 0 {
		t.Fatalf("recall mode counts = %v", m)
	}
	active, err := GetActiveContext(dir, ws)
	if err != nil {
		t.Fatal(err)
	}
	if m := active["verification_modes"].(map[string]int); m[VerificationSelfAssertedOpen] != 1 {
		t.Fatalf("active context mode counts = %v", m)
	}
	// run prompts inject promoted memory; a self-asserted fact must say so there too
	if p := applyActiveContextToPrompt(dir, ws, "BASE", ""); !strings.Contains(p, "api base (self-asserted in open mode, not peer-verified): the api base is /api") {
		t.Fatalf("prompt must tag the self-asserted entry, got %q", p)
	}
}

// An explicit require_verification:true still tightens in open mode: the entry waits
// for distinct authenticated verifiers instead of self-promoting.
func TestOpenModeTightenedProposalStaysPending(t *testing.T) {
	dir := t.TempDir()
	quorumSettings(t, dir)
	on := true
	e, err := ProposeContext(dir, "wsOpenTight", ProposeContextRequest{Content: "careful", OpenMode: true, RequireVerification: &on})
	if err != nil {
		t.Fatal(err)
	}
	if e.Promoted || e.Status != "pending" || e.VerificationMode != "" {
		t.Fatalf("tightened open-mode proposal must stay pending with no mode, got status=%s promoted=%v mode=%q", e.Status, e.Promoted, e.VerificationMode)
	}
}

// OpenMode is set by the HTTP layer only; a client body cannot claim it.
func TestProposeRequestOpenModeIsNotClientDecodable(t *testing.T) {
	var req ProposeContextRequest
	if err := json.Unmarshal([]byte(`{"content":"x","OpenMode":true,"open_mode":true}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.OpenMode {
		t.Fatalf("OpenMode must not be decodable from a request body")
	}
}

// Authenticated behavior is unchanged: distinct principals, author excluded. The
// promoted entry is labelled peer_verified; the single-agent setting is labelled too.
func TestAuthenticatedModesAreLabelled(t *testing.T) {
	dir := t.TempDir()
	ws := "wsAuthModes"
	quorumSettings(t, dir)
	e, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "quorum fact", Source: "alice"})
	if e.Promoted || e.VerificationMode != "" {
		t.Fatalf("authenticated proposal must start pending with no mode, got promoted=%v mode=%q", e.Promoted, e.VerificationMode)
	}
	VerifyContext(dir, ws, e.ID, "alice", true, "")
	got, _ := VerifyContext(dir, ws, e.ID, "bob", true, "")
	if got.Promoted {
		t.Fatalf("author + one peer must not promote at threshold 2")
	}
	got, _ = VerifyContext(dir, ws, e.ID, "carol", true, "")
	if !got.Promoted || got.VerificationMode != VerificationPeer {
		t.Fatalf("two distinct peers must promote as peer_verified, got promoted=%v mode=%q", got.Promoted, got.VerificationMode)
	}
	// a peer withdrawing demotes it and clears the trust label
	got, _ = VerifyContext(dir, ws, e.ID, "carol", false, "")
	if got.Promoted || got.VerificationMode != "" {
		t.Fatalf("demoted entry must lose its mode, got promoted=%v mode=%q", got.Promoted, got.VerificationMode)
	}

	off := false
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off})
	solo, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "solo fact", Source: "solo"})
	if !solo.Promoted || solo.VerificationMode != VerificationSingleAgent {
		t.Fatalf("single-agent setting must promote as single_agent, got promoted=%v mode=%q", solo.Promoted, solo.VerificationMode)
	}
}

// A self-asserted open-mode fact that later collects a full quorum of authenticated
// peers is upgraded to peer_verified; one peer is not enough.
func TestSelfAssertedEntryUpgradesOnPeerQuorum(t *testing.T) {
	dir := t.TempDir()
	ws := "wsUpgrade"
	quorumSettings(t, dir)
	e, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "open fact", OpenMode: true})
	got, _ := VerifyContext(dir, ws, e.ID, "bob", true, "")
	if got.VerificationMode != VerificationSelfAssertedOpen {
		t.Fatalf("one peer must not upgrade a self-asserted fact, got %q", got.VerificationMode)
	}
	got, _ = VerifyContext(dir, ws, e.ID, "carol", true, "")
	if !got.Promoted || got.VerificationMode != VerificationPeer {
		t.Fatalf("a full peer quorum must upgrade to peer_verified, got promoted=%v mode=%q", got.Promoted, got.VerificationMode)
	}
	// the upgrade runs on the workspace quorum, so one dissent is outvoted exactly as
	// on a natively peer-verified entry
	if got.RequiredVerifications != 2 {
		t.Fatalf("authenticated votes must raise the quorum to the threshold, got %d", got.RequiredVerifications)
	}
	got, _ = VerifyContext(dir, ws, e.ID, "dave", false, "")
	if !got.Promoted || got.Status != "verified" || got.VerificationMode != VerificationPeer {
		t.Fatalf("one dissent after the upgrade must not reject, got status=%s promoted=%v mode=%q", got.Status, got.Promoted, got.VerificationMode)
	}
}

// Open mode is a property of each write. Once an authenticated principal writes to an
// open-mode entry it needs the workspace quorum, so one principal cannot reject,
// rewrite and re-promote it alone, and content rewritten under authentication is
// never labelled self-asserted.
func TestAuthenticatedWritesRegateOpenModeEntry(t *testing.T) {
	dir := t.TempDir()
	ws := "wsRegate"
	quorumSettings(t, dir)
	e, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "v1", OpenMode: true})
	root := ContextActor{ID: "root", Admin: true}

	got, err := VerifyContextAs(dir, ws, e.ID, root, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" || got.Promoted || got.RequiredVerifications != 2 {
		t.Fatalf("an authenticated dissent must demote to pending under the quorum, got status=%s promoted=%v required=%d", got.Status, got.Promoted, got.RequiredVerifications)
	}
	if got, err = UpdateContextContent(dir, ws, e.ID, "REWRITTEN", root); err != nil {
		t.Fatalf("admin edit of the now-pending entry: %v", err)
	}
	if got.Promoted || got.RequiredVerifications != 2 {
		t.Fatalf("authenticated edit must stay pending under the quorum, got promoted=%v required=%d", got.Promoted, got.RequiredVerifications)
	}
	if got, _ = VerifyContextAs(dir, ws, e.ID, root, true, ""); got.Promoted {
		t.Fatalf("one principal must not re-promote rewritten open-mode memory alone")
	}
	// the editor wrote the served revision, so its approval is not a peer's (WS-12:
	// the store's peer rule excludes the revision author as well as the entry author)
	if got, _ = VerifyContext(dir, ws, e.ID, "bob", true, ""); got.Promoted {
		t.Fatalf("the editor plus one peer must not promote rewritten memory under a quorum of 2")
	}
	got, _ = VerifyContext(dir, ws, e.ID, "carol", true, "")
	if !got.Promoted || got.VerificationMode != VerificationPeer {
		t.Fatalf("two distinct peers must promote as peer_verified, got promoted=%v mode=%q", got.Promoted, got.VerificationMode)
	}
	// an authenticated edit of a still self-asserted entry re-gates it on its own
	rw, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "rw1", Permission: "readwrite", OpenMode: true})
	if got, _ = UpdateContextContent(dir, ws, rw.ID, "rw2", root); got.Promoted || got.RequiredVerifications != 2 {
		t.Fatalf("authenticated edit must re-gate to the quorum, got promoted=%v required=%d", got.Promoted, got.RequiredVerifications)
	}

	// single-agent setting: content rewritten under authentication is that principal's
	// word, not an open-mode self-assertion
	off := false
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off})
	solo, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "s1", Permission: "readwrite", OpenMode: true})
	if _, err := UpdateContextContent(dir, ws, solo.ID, "s2", root); err != nil {
		t.Fatal(err)
	}
	got, _ = VerifyContextAs(dir, ws, solo.ID, root, true, "")
	if !got.Promoted || got.VerificationMode != VerificationSingleAgent {
		t.Fatalf("authenticated rewrite must be labelled single_agent, got promoted=%v mode=%q", got.Promoted, got.VerificationMode)
	}
}

// Entries an older build proposed in open mode were stored pending with the full
// quorum and could never promote. An open-mode verify now asserts them like a fresh
// open-mode proposal; an explicit require_verification:true proposal still waits.
func TestOpenModeVerifyAssertsLegacyPendingEntry(t *testing.T) {
	dir := t.TempDir()
	ws := "wsLegacyOpen"
	quorumSettings(t, dir)
	pending := func(id, source string) map[string]any {
		return map[string]any{
			"id": id, "workspace_id": ws, "title": "", "content": id + " body", "source": source,
			"permission": "readonly", "status": "pending", "promoted": false, "required_verifications": 2,
			"verifications": []map[string]any{{"agent": source, "approve": true, "at": "2026-01-01T00:00:00Z"}},
			"created_at":    "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(legacyContextEntriesPath(dir, ws), []map[string]any{pending("legacy", OpenModeIdentity), pending("authed", "alice")}); err != nil {
		t.Fatal(err)
	}
	on := true
	tight, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "careful", OpenMode: true, RequireVerification: &on})
	open := ContextActor{ID: OpenModeIdentity, Admin: true, OpenMode: true}

	got, err := VerifyContextAs(dir, ws, "legacy", open, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Promoted || got.RequiredVerifications != 1 || got.VerificationMode != VerificationSelfAssertedOpen {
		t.Fatalf("legacy open-mode entry must be asserted, got promoted=%v required=%d mode=%q", got.Promoted, got.RequiredVerifications, got.VerificationMode)
	}
	if got, _ = VerifyContextAs(dir, ws, tight.ID, open, true, ""); got.Promoted || got.RequiredVerifications != 2 {
		t.Fatalf("require_verification:true must keep waiting for peers, got promoted=%v required=%d", got.Promoted, got.RequiredVerifications)
	}
	if got, _ = VerifyContextAs(dir, ws, "authed", open, true, ""); got.Promoted {
		t.Fatalf("an entry proposed under authentication keeps its quorum")
	}
}

// Entries persisted before verification_mode existed are labelled on read.
func TestLegacyEntriesInferVerificationMode(t *testing.T) {
	dir := t.TempDir()
	ws := "wsLegacyMode"
	quorumSettings(t, dir)
	approve := func(agents ...string) []map[string]any {
		out := []map[string]any{}
		for _, a := range agents {
			out = append(out, map[string]any{"agent": a, "approve": true, "at": "2026-01-01T00:00:00Z"})
		}
		return out
	}
	legacy := []map[string]any{
		{"id": "peer", "source": "alice", "required_verifications": 2, "verifications": approve("bob", "carol")},
		{"id": "solo", "source": "solo", "required_verifications": 1, "verifications": approve("solo")},
		{"id": "open", "source": OpenModeIdentity, "required_verifications": 1, "verifications": approve(OpenModeIdentity)},
		// promoted before author exclusion existed: the author's own vote carried it
		{"id": "authorvote", "source": "dave", "required_verifications": 2, "verifications": approve("dave", "erin")},
	}
	for i, e := range legacy {
		e["workspace_id"], e["title"], e["content"] = ws, "legacy fact", "legacy fact body"
		e["permission"], e["status"], e["promoted"] = "readonly", "verified", true
		e["search_tokens"] = []string{"legacy", "fact", "body"}
		e["created_at"] = "2026-01-01T00:00:0" + string(rune('0'+i)) + "Z"
		e["updated_at"] = e["created_at"]
	}
	legacy = append(legacy, map[string]any{
		"id": "pending", "workspace_id": ws, "title": "legacy fact", "content": "pending body", "source": "alice",
		"permission": "readonly", "status": "pending", "promoted": false, "required_verifications": 2,
		"verifications": approve("bob"), "created_at": "2026-01-01T00:00:09Z", "updated_at": "2026-01-01T00:00:09Z",
	})
	if err := os.MkdirAll(filepath.Join(dir, "workspaces", ws), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(legacyContextEntriesPath(dir, ws), legacy); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"peer":       VerificationPeer,
		"solo":       VerificationSingleAgent,
		"open":       VerificationSelfAssertedOpen,
		"authorvote": VerificationSingleAgent,
		"pending":    "",
	}

	all, err := ListContextEntries(dir, ws, "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.VerificationMode != want[e.ID] {
			t.Fatalf("list: legacy %s mode = %q, want %q", e.ID, e.VerificationMode, want[e.ID])
		}
	}
	res, err := RecallContext(dir, ws, "legacy", nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	got := res["entries"].([]ContextEntry)
	if len(got) != 4 {
		t.Fatalf("recall returned %d entries, want the 4 promoted", len(got))
	}
	for _, e := range got {
		if e.VerificationMode != want[e.ID] {
			t.Fatalf("recall: legacy %s mode = %q, want %q", e.ID, e.VerificationMode, want[e.ID])
		}
	}
	if m := recallModes(t, res); m[VerificationPeer] != 1 || m[VerificationSingleAgent] != 2 || m[VerificationSelfAssertedOpen] != 1 {
		t.Fatalf("recall mode counts = %v", m)
	}
	// the legacy file was imported once and moved aside as a backup
	if _, err := os.Stat(legacyContextEntriesPath(dir, ws)); !os.IsNotExist(err) {
		t.Fatalf("legacy context_entries.json must be moved aside after import, stat err = %v", err)
	}
	if _, err := os.Stat(legacyContextEntriesPath(dir, ws) + ".govstore-import.bak"); err != nil {
		t.Fatalf("legacy import must keep a backup: %v", err)
	}
	// a second read labels the same way from the store alone
	res, err = RecallContext(dir, ws, "legacy", nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	if m := recallModes(t, res); m[VerificationPeer] != 1 || m[VerificationSingleAgent] != 2 || m[VerificationSelfAssertedOpen] != 1 {
		t.Fatalf("recall mode counts after import = %v", m)
	}
}

// Content edits are bound to the author or an admin, and still reset verification.
func TestUpdateContextContentAuthorBinding(t *testing.T) {
	dir := t.TempDir()
	ws := "wsEditBind"
	off := false
	writeTestSettings(t, dir, appSettings{RequireMultiAgentVerification: &off})
	e, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "v1", Source: "alice", Permission: "readwrite"})

	for _, ed := range []ContextActor{{ID: "mallory"}, {ID: ""}, {ID: "ALICE"}} {
		if _, err := UpdateContextContent(dir, ws, e.ID, "hijacked", ed); !errors.Is(err, ErrNotEntryAuthor) {
			t.Fatalf("editor %+v: want ErrNotEntryAuthor, got %v", ed, err)
		}
	}
	got, err := UpdateContextContent(dir, ws, e.ID, "v2", ContextActor{ID: "alice"})
	if err != nil {
		t.Fatalf("author edit: %v", err)
	}
	if got.Content != "v2" || got.Promoted || len(got.Verifications) != 0 || got.VerificationMode != "" {
		t.Fatalf("author edit must reset verification, got promoted=%v verifications=%d mode=%q", got.Promoted, len(got.Verifications), got.VerificationMode)
	}
	if _, err := UpdateContextContent(dir, ws, e.ID, "v3", ContextActor{ID: "root", Admin: true}); err != nil {
		t.Fatalf("admin edit: %v", err)
	}
	// empty content is a client error, as in ProposeContext, so a misspelled field
	// cannot blank a memory
	if _, err := UpdateContextContent(dir, ws, e.ID, "  ", ContextActor{ID: "alice"}); !IsInvalidInput(err) {
		t.Fatalf("empty content: want invalid input, got %v", err)
	}
}

// ground reports the promoted-memory count per verification mode.
func TestGroundingReportsMemoryVerificationModes(t *testing.T) {
	dir := t.TempDir()
	ws := "wsGroundModes"
	writeSnapshotWithRoot(t, dir, ws, t.TempDir())
	core := filepath.Join(t.TempDir(), "xmustard-core")
	if err := os.WriteFile(core, []byte("#!/bin/sh\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)
	quorumSettings(t, dir)
	if _, err := ProposeContext(dir, ws, ProposeContextRequest{Content: "open fact", OpenMode: true}); err != nil {
		t.Fatal(err)
	}
	peer, _ := ProposeContext(dir, ws, ProposeContextRequest{Content: "peer fact", Source: "alice"})
	VerifyContext(dir, ws, peer.ID, "bob", true, "")
	VerifyContext(dir, ws, peer.ID, "carol", true, "")

	g, err := BuildSessionGrounding(dir, ws)
	if err != nil {
		t.Fatal(err)
	}
	m := g.MemoryVerificationModes
	if m[VerificationSelfAssertedOpen] != 1 || m[VerificationPeer] != 1 || m[VerificationSingleAgent] != 0 {
		t.Fatalf("ground memory_verification_modes = %v", m)
	}
}
