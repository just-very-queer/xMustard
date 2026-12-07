package workspaceops

import (
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGenerateTokenDoesNotCreateOrOverwritePrincipal(t *testing.T) {
	t.Setenv("XMUSTARD_AUTH_TOKENS", "")
	dir := t.TempDir()
	fileToken, err := MintIdentityToken(dir, "same-id", "reader", 3600, []string{"workspace-a"}, TokenIdentity{Owner: "owner-a", Kind: PrincipalAgent})
	if err != nil {
		t.Fatal(err)
	}
	before, err := loadTokenRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	envToken, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if envToken == fileToken || !strings.HasPrefix(envToken, "xmt_") {
		t.Fatalf("unexpected generated secret")
	}
	// Following the recovery guidance only updates XMUSTARD_AUTH_TOKENS. Removing
	// that entry leaves no persisted credential for it, and leaves same-ID claims intact.
	t.Setenv("XMUSTARD_AUTH_TOKENS", "same-id:reader:"+envToken)
	if p := ResolveToken(dir, envToken); p == nil || p.ID != "same-id" {
		t.Fatalf("generated environment secret did not authenticate before removal: %+v", p)
	}
	t.Setenv("XMUSTARD_AUTH_TOKENS", "")
	if ResolveToken(dir, envToken) != nil {
		t.Fatal("generated environment secret unexpectedly authenticates after removal")
	}
	after, err := loadTokenRecords(dir)
	if err != nil || len(after) != 1 || len(before) != 1 || !reflect.DeepEqual(after[0], before[0]) {
		t.Fatalf("secret generation changed same-ID record: before=%+v after=%+v err=%v", before, after, err)
	}
	p := ResolveToken(dir, fileToken)
	if p == nil || p.Role != "reader" || p.Owner != "owner-a" || len(p.Workspaces) != 1 || p.Workspaces[0] != "workspace-a" {
		t.Fatalf("same-ID file principal claims changed: %+v", p)
	}
}
func TestMintResolveRevokeToken(t *testing.T) {
	dir := t.TempDir()
	if HasAuthConfigured(dir) {
		t.Fatal("fresh dir should have no auth configured")
	}
	raw, err := MintToken(dir, "agent-a", "agent")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !strings.HasPrefix(raw, "xmt_") || len(raw) < 20 {
		t.Fatalf("unexpected token format: %q", raw)
	}
	if !HasAuthConfigured(dir) {
		t.Fatal("auth should now be configured")
	}
	// the raw token is NOT stored — only its hash
	recs, _ := loadTokenRecords(dir)
	if len(recs) != 1 || recs[0].TokenSHA256 == raw || strings.Contains(recs[0].TokenSHA256, raw) {
		t.Fatalf("raw token must not be persisted: %+v", recs)
	}

	p := ResolveToken(dir, raw)
	if p == nil || p.ID != "agent-a" || p.Role != "agent" {
		t.Fatalf("resolve failed: %+v", p)
	}
	if ResolveToken(dir, "xmt_wrong") != nil {
		t.Fatal("unknown token must not resolve")
	}
	if ResolveToken(dir, "") != nil {
		t.Fatal("empty token must not resolve")
	}

	// re-mint replaces (old token invalid)
	raw2, _ := MintToken(dir, "agent-a", "admin")
	if ResolveToken(dir, raw) != nil {
		t.Fatal("old token should be invalid after re-mint")
	}
	if p := ResolveToken(dir, raw2); p == nil || p.Role != "admin" {
		t.Fatalf("re-minted admin token: %+v", p)
	}

	if err := RevokeToken(dir, "agent-a"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if ResolveToken(dir, raw2) != nil {
		t.Fatal("revoked token must not resolve")
	}
}

func TestMintTokenValidation(t *testing.T) {
	dir := t.TempDir()
	if _, err := MintToken(dir, "../evil", "agent"); err == nil {
		t.Fatal("path-traversal id must be rejected")
	}
	if _, err := MintToken(dir, "ok", "superuser"); err == nil {
		t.Fatal("unknown role must be rejected")
	}
	// the open-mode identity is reserved: a principal under it would pass as the
	// author of every open-mode memory
	for _, id := range []string{OpenModeIdentity, "Anonymous", " ANONYMOUS "} {
		if _, err := MintScopedToken(dir, id, "agent", 0, nil); err == nil {
			t.Fatalf("reserved id %q must be rejected", id)
		}
	}
	if _, err := MintToken(dir, "ok", "admin"); err != nil {
		t.Fatalf("valid admin mint should succeed: %v", err)
	}
}

func TestLegacyTokenFixtureSurvivesStoreUpdate(t *testing.T) {
	dir := t.TempDir()
	raw := "xmt_legacy-token-fixture"
	fixture := []tokenRecord{{
		ID: "legacy", Role: "agent", TokenSHA256: hashToken(raw), CreatedAt: nowUTC(),
	}}
	if err := writeJSON(tokensPath(dir), fixture); err != nil {
		t.Fatal(err)
	}
	if got := ResolveToken(dir, raw); got == nil || got.ID != "legacy" || got.Owner != "legacy" {
		t.Fatalf("legacy token fixture did not resolve with backward-compatible identity: %+v", got)
	}
	if _, err := MintToken(dir, "new-agent", "agent"); err != nil {
		t.Fatalf("update token store: %v", err)
	}
	if got := ResolveToken(dir, raw); got == nil || got.ID != "legacy" || got.Owner != "legacy" {
		t.Fatalf("legacy token was lost after a store update: %+v", got)
	}
}

func TestRepeatedRotationPreservesConfiguredShortTTL(t *testing.T) {
	dir := t.TempDir()
	if _, err := MintTokenTTL(dir, "short", "reader", 2); err != nil {
		t.Fatal(err)
	}
	for rotation := 1; rotation <= 3; rotation++ {
		if _, err := RotateTokenPreservingClaims(dir, "short"); err != nil {
			t.Fatalf("rotation %d: %v", rotation, err)
		}
		recs, err := loadTokenRecords(dir)
		if err != nil || len(recs) != 1 {
			t.Fatalf("rotation %d records=%+v err=%v", rotation, recs, err)
		}
		created, cErr := time.Parse(time.RFC3339Nano, recs[0].CreatedAt)
		expires, eErr := time.Parse(time.RFC3339Nano, recs[0].ExpiresAt)
		if cErr != nil || eErr != nil || expires.Sub(created) != 2*time.Second {
			t.Fatalf("rotation %d eroded lifetime: record=%+v", rotation, recs[0])
		}
	}
}

func TestRotateTokenPreservesPrincipalClaims(t *testing.T) {
	serverDir := t.TempDir()
	clientDir := t.TempDir()
	old, err := MintIdentityToken(serverDir, "scoped", "proposer", 3600, []string{"workspace-a"}, TokenIdentity{
		Owner: "service-owner", Kind: PrincipalAgent,
	})
	if err != nil {
		t.Fatalf("mint scoped token: %v", err)
	}
	originalRecords, err := loadTokenRecords(serverDir)
	if err != nil || len(originalRecords) != 1 {
		t.Fatalf("read original claims: records=%+v err=%v", originalRecords, err)
	}
	originalRecords[0].CreatedAt = time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	originalRecords[0].ExpiresAt = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if err := writeJSON(tokensPath(serverDir), originalRecords); err != nil {
		t.Fatal(err)
	}
	before := originalRecords[0].principal()
	if ResolveToken(serverDir, old) != nil {
		t.Fatal("expired recovery fixture unexpectedly resolves")
	}
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(clientDir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(workingDir)
	rotated, err := RotateTokenPreservingClaims(serverDir, "scoped")
	if err != nil {
		t.Fatalf("rotate from client working directory: %v", err)
	}
	if ResolveToken(serverDir, old) != nil {
		t.Fatal("old secret still resolves after rotation")
	}
	after := ResolveToken(serverDir, rotated)
	if after == nil || after.Role != before.Role || after.Owner != before.Owner || after.Kind != before.Kind ||
		len(after.Workspaces) != 1 || after.Workspaces[0] != "workspace-a" || after.AllowsWorkspace("workspace-b") {
		t.Fatalf("rotation broadened or changed principal claims: record=%+v after=%+v", originalRecords[0], after)
	}
	recs, err := loadTokenRecords(serverDir)
	if err != nil || len(recs) != 1 || recs[0].ExpiresAt == "" {
		t.Fatalf("rotation did not retain expiring lifetime policy: records=%+v err=%v", recs, err)
	}
	oldCreated, oldErr := time.Parse(time.RFC3339Nano, originalRecords[0].CreatedAt)
	oldExpires, oldExpiresErr := time.Parse(time.RFC3339Nano, originalRecords[0].ExpiresAt)
	newCreated, newErr := time.Parse(time.RFC3339Nano, recs[0].CreatedAt)
	newExpires, newExpiresErr := time.Parse(time.RFC3339Nano, recs[0].ExpiresAt)
	if oldErr != nil || oldExpiresErr != nil || newErr != nil || newExpiresErr != nil ||
		oldExpires.Sub(oldCreated)-newExpires.Sub(newCreated) > time.Second ||
		newExpires.Sub(newCreated)-oldExpires.Sub(oldCreated) > time.Second {
		t.Fatalf("rotation changed token lifetime policy: old=%+v new=%+v", originalRecords[0], recs[0])
	}
}

func TestConcurrentTokenStoreNoLostUpdate(t *testing.T) {
	dir := t.TempDir()
	// Concurrent mints of distinct ids must all persist (no lost-update). Without
	// lockTokenStore the load-modify-write races and most records vanish.
	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = MintToken(dir, "agent-"+itoa(i), "agent")
		}(i)
	}
	wg.Wait()
	recs, _ := loadTokenRecords(dir)
	if len(recs) != n {
		t.Fatalf("expected %d persisted tokens after concurrent mint, got %d", n, len(recs))
	}

	// A revoke racing a concurrent mint of a different id must not be lost.
	revoked, _ := MintToken(dir, "victim", "agent")
	var wg2 sync.WaitGroup
	wg2.Add(2)
	go func() { defer wg2.Done(); _ = RevokeToken(dir, "victim") }()
	go func() { defer wg2.Done(); _, _ = MintToken(dir, "bystander", "agent") }()
	wg2.Wait()
	if ResolveToken(dir, revoked) != nil {
		t.Fatal("revoke must not be resurrected by a concurrent mint")
	}
}

func TestTokenExpiry(t *testing.T) {
	dir := t.TempDir()
	// a token that expired one second ago must not resolve.
	raw, err := MintTokenTTL(dir, "ephemeral", "agent", -1) // negative ttl is rejected
	if err == nil {
		t.Fatal("negative ttl must be rejected")
	}
	// mint with a 1s TTL, then force its ExpiresAt into the past on disk.
	raw, err = MintTokenTTL(dir, "ephemeral", "agent", 1)
	if err != nil {
		t.Fatalf("mint ttl: %v", err)
	}
	if ResolveToken(dir, raw) == nil {
		t.Fatal("freshly minted token within TTL should resolve")
	}
	recs, _ := loadTokenRecords(dir)
	for i := range recs {
		if recs[i].ID == "ephemeral" {
			recs[i].ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		}
	}
	if err := writeJSON(tokensPath(dir), recs); err != nil {
		t.Fatalf("write: %v", err)
	}
	if ResolveToken(dir, raw) != nil {
		t.Fatal("expired token must be rejected")
	}
	// a non-expiring token (ttl 0) keeps resolving.
	raw0, _ := MintTokenTTL(dir, "forever", "agent", 0)
	if ResolveToken(dir, raw0) == nil {
		t.Fatal("non-expiring token should resolve")
	}
}

func TestRotateToken(t *testing.T) {
	dir := t.TempDir()
	old, err := MintToken(dir, "rot", "agent")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	fresh, err := RotateToken(dir, "rot", 0)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if fresh == old {
		t.Fatal("rotate must issue a different secret")
	}
	if ResolveToken(dir, old) != nil {
		t.Fatal("old secret must be invalid after rotation")
	}
	p := ResolveToken(dir, fresh)
	if p == nil || p.ID != "rot" || p.Role != "agent" {
		t.Fatalf("rotated token keeps id+role: %+v", p)
	}
	// rotating an unknown id fails.
	if _, err := RotateToken(dir, "nope", 0); err == nil {
		t.Fatal("rotating a non-existent id must fail")
	}
}

func TestAuthAuditLog(t *testing.T) {
	dir := t.TempDir()
	// reset the process-global refusal throttle so this test is order-independent.
	resetAuditThrottle()

	RecordAuthAudit(dir, AuthAuditEvent{Action: "mint", Actor: "admin", TokenID: "a"})
	RecordAuthAudit(dir, AuthAuditEvent{Action: "denied", Actor: "anonymous", Detail: "no token"})
	RecordAuthAudit(dir, AuthAuditEvent{Action: ""}) // empty action is dropped
	events := ListAuthAudit(dir, 0)
	if len(events) != 2 {
		t.Fatalf("expected 2 recorded events, got %d: %+v", len(events), events)
	}
	// newest-first ordering, and the denial is captured.
	if events[0].Action != "denied" {
		t.Fatalf("newest event should be the denial: %+v", events[0])
	}
	if events[0].EventID == "" || events[0].CreatedAt == "" {
		t.Fatal("audit events must be stamped with id + time")
	}
}

func TestAuthAuditDeniedThrottle(t *testing.T) {
	dir := t.TempDir()
	resetAuditThrottle()

	// a burst of denied events within the interval persists only the first, but the
	// suppressed count is preserved on a later write so the flood stays visible.
	for i := 0; i < 50; i++ {
		RecordAuthAudit(dir, AuthAuditEvent{Action: "denied", Actor: "anonymous", Detail: "flood"})
	}
	events := ListAuthAudit(dir, 0)
	if len(events) != 1 {
		t.Fatalf("burst should persist exactly one denied event, got %d", len(events))
	}
	// a mint (not throttled) always lands.
	RecordAuthAudit(dir, AuthAuditEvent{Action: "mint", Actor: "admin", TokenID: "x"})
	if got := len(ListAuthAudit(dir, 0)); got != 2 {
		t.Fatalf("mint must not be throttled, got %d events", got)
	}
}

// A refused goal approval has its own bucket: a plain denial in the same second does not
// suppress it, and a burst of refused approvals (reachable without a credential) writes
// once, with the rest counted on the next event. Buckets are per audit file.
func TestAuthAuditApprovalDeniedThrottle(t *testing.T) {
	resetAuditThrottle()
	dir := t.TempDir()
	RecordAuthAudit(dir, AuthAuditEvent{Action: "denied", Actor: "anonymous", Detail: "flood"})
	for i := 0; i < 50; i++ {
		RecordAuthAudit(dir, AuthAuditEvent{Action: AuthAuditApprovalDenied, Actor: "anonymous", Detail: "goal approval refused"})
	}
	var denied, approvals int
	for _, ev := range ListAuthAudit(dir, 0) {
		switch ev.Action {
		case "denied":
			denied++
		case AuthAuditApprovalDenied:
			approvals++
		}
	}
	if denied != 1 || approvals != 1 {
		t.Fatalf("one denied and one approval_denied event must persist, got %d and %d", denied, approvals)
	}
	other := t.TempDir()
	RecordAuthAudit(other, AuthAuditEvent{Action: AuthAuditApprovalDenied, Actor: "anonymous"})
	if got := len(ListAuthAudit(other, 0)); got != 1 {
		t.Fatalf("another audit file has its own bucket, got %d events", got)
	}
	// the suppressed burst is counted on the next write after the interval
	auditThrottleMu.Lock()
	auditThrottle[auditThrottleKey{dataDir: dir, action: AuthAuditApprovalDenied}].last = time.Now().Add(-2 * minDeniedInterval)
	auditThrottleMu.Unlock()
	RecordAuthAudit(dir, AuthAuditEvent{Action: AuthAuditApprovalDenied, Actor: "anonymous", Detail: "goal approval refused"})
	if ev := ListAuthAudit(dir, 0)[0]; !strings.Contains(ev.Detail, "+49 suppressed") {
		t.Fatalf("the next approval_denied event must count the suppressed burst: %q", ev.Detail)
	}
	// a detail at the field cap keeps the count
	auditThrottleMu.Lock()
	auditThrottle[auditThrottleKey{dataDir: dir, action: AuthAuditApprovalDenied}].suppressed = 7
	auditThrottle[auditThrottleKey{dataDir: dir, action: AuthAuditApprovalDenied}].last = time.Now().Add(-2 * minDeniedInterval)
	auditThrottleMu.Unlock()
	RecordAuthAudit(dir, AuthAuditEvent{Action: AuthAuditApprovalDenied, Detail: strings.Repeat("x", 3*authFieldMax)})
	if ev := ListAuthAudit(dir, 0)[0]; !strings.Contains(ev.Detail, "+7 suppressed") {
		t.Fatalf("a long detail must not cut the suppressed count off: %q", ev.Detail[len(ev.Detail)-40:])
	}
}

func TestAuthAuditFieldClip(t *testing.T) {
	dir := t.TempDir()
	resetAuditThrottle()
	huge := strings.Repeat("A", 100000)
	RecordAuthAudit(dir, AuthAuditEvent{Action: "denied", Path: huge, RemoteAddr: huge})
	ev := ListAuthAudit(dir, 0)[0]
	if len(ev.Path) > authFieldMax+4 || len(ev.RemoteAddr) > authFieldMax+4 {
		t.Fatalf("attacker fields must be clipped: path=%d addr=%d", len(ev.Path), len(ev.RemoteAddr))
	}
}

// Token administration outlives every other auth audit event: a flood of
// registrations or denials rolls off before one mint, revoke or rotate.
func TestAuthAuditKeepsTokenAdministration(t *testing.T) {
	events := []AuthAuditEvent{{Action: "mint", Detail: "first"}}
	for i := 0; i < 10; i++ {
		events = append(events, AuthAuditEvent{Action: "register", Detail: strconv.Itoa(i)})
	}
	events = append(events, AuthAuditEvent{Action: "revoke"}, AuthAuditEvent{Action: "denied", Detail: "last"})
	kept := trimAuthAudit(append([]AuthAuditEvent(nil), events...), 4)
	if len(kept) != 4 || kept[0].Action != "mint" || kept[1].Detail != "9" || kept[2].Action != "revoke" || kept[3].Detail != "last" {
		t.Fatalf("want mint, the newest register, revoke, the denial; got %+v", kept)
	}
	admins := []AuthAuditEvent{{Action: "mint", Detail: "a"}, {Action: "rotate", Detail: "b"}, {Action: "revoke", Detail: "c"}}
	if kept := trimAuthAudit(admins, 2); len(kept) != 2 || kept[0].Detail != "b" {
		t.Fatalf("over the cap with token administration alone, the oldest goes: %+v", kept)
	}

	dataDir := t.TempDir()
	seed := []AuthAuditEvent{{EventID: "m", Action: "mint", Actor: "root-op", TokenID: "ci-bot", CreatedAt: "2026-01-01T00:00:00Z"}}
	for i := 1; i < authAuditMax; i++ {
		seed = append(seed, AuthAuditEvent{EventID: strconv.Itoa(i), Action: "register", Actor: "ada", CreatedAt: "2026-01-01T00:00:01Z"})
	}
	if err := writeJSON(authAuditPath(dataDir), seed); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		RecordAuthAudit(dataDir, AuthAuditEvent{Action: "register", Actor: "ada"})
	}
	all := ListAuthAudit(dataDir, 0)
	mint := false
	for _, ev := range all {
		mint = mint || (ev.Action == "mint" && ev.TokenID == "ci-bot")
	}
	if len(all) != authAuditMax || !mint {
		t.Fatalf("registrations evicted the mint: %d events, mint kept %v", len(all), mint)
	}
}
