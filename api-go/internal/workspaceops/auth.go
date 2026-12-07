package workspaceops

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// lockTokenStore serializes the load-modify-write on agent_tokens.json, in this
// process and across processes (the API and the ops CLI both mint and revoke).
// Without it, concurrent mint/rotate/revoke calls race (last-writer-wins drops the
// other's change — a lost revoke would silently resurrect a token while reporting
// success).
func lockTokenStore(dataDir string) (func(), error) { return lockStore(tokensPath(dataDir)) }

// maxTTLSeconds bounds a token's lifetime well under the int64-nanosecond overflow
// of time.Duration (~292 years), so an attacker-supplied huge ttl can't wrap to a
// negative/already-expired instant.
const maxTTLSeconds = 100 * 365 * 24 * 3600 // ~100 years

// Bearer-token auth for self-hosted deployments. Each principal gets its own token
// mapped to an identity; the verify path authenticates via that token rather than a
// caller-asserted string, so one token cannot stand in for multiple distinct
// identities. Tokens are stored hashed (sha256) at rest; the raw token is returned
// once at mint time and is not recoverable.

type Principal struct {
	ID string `json:"id"`
	// Role is the token's role spec as minted: one role or several joined with "+"
	// (see auth_roles.go). Legacy specs are admin, agent and readonly.
	Role string `json:"role"`
	// Roles is the expanded set Role holds (every role implies reader; admin holds
	// all). Filled when a token resolves.
	Roles []string `json:"roles,omitempty"`
	// Workspaces, when non-empty, restricts this principal to those workspace ids
	// (per-worker token scoping). Empty/nil means unrestricted — backward-compatible
	// with existing unscoped tokens and operator/env tokens.
	Workspaces []string `json:"workspaces,omitempty"`
	// Owner is who operates the principal and Kind whether it is a human or an agent
	// (PAR-PROV-05, D-16). A token minted without them is its own owner, of kind agent.
	// They are recorded with every memory write, and the owner-distinct policy compares
	// owners instead of token ids.
	Owner string `json:"owner,omitempty"`
	Kind  string `json:"kind,omitempty"`
	// PresenceOnly marks a human's token that is accepted only when typed at the
	// xmustard-ops terminal prompt (WS-57): the API refuses it as a bearer token and the
	// ops CLI refuses it from a file or the environment, so no configuration an agent
	// process reads has to hold it.
	PresenceOnly bool `json:"presence_only,omitempty"`
	// DelegatedBy names the principal that delegated this token (WS-N13, OQ-N13
	// default): the delegate is a SEPARATE principal with its own identity, roles and
	// votes, and approval is never inherited from the parent. Capabilities is the scope
	// the parent granted (the roles the delegate may exercise); Roles never exceeds it.
	// A delegated token is never a human approver and never an admin: approval and
	// operator capabilities are not delegable.
	DelegatedBy  string   `json:"delegated_by,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	// DelegationExceeded marks a stored record whose role is wider than the capabilities
	// its parent granted. Resolution caps the roles anyway; the middleware refuses the
	// token so a hand-edited store cannot widen a delegation.
	DelegationExceeded bool `json:"delegation_exceeded,omitempty"`
}

// AllowsWorkspace reports whether the principal may act on workspaceID. An empty
// scope claim is unrestricted.
func (p *Principal) AllowsWorkspace(workspaceID string) bool {
	if p == nil || len(p.Workspaces) == 0 {
		return true
	}
	for _, w := range p.Workspaces {
		if w == workspaceID {
			return true
		}
	}
	return false
}

type tokenRecord struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	TokenSHA256 string `json:"token_sha256"`
	CreatedAt   string `json:"created_at"`
	// ExpiresAt is an RFC3339 instant after which the token is rejected; empty
	// means it never expires. Enforced in ResolveToken.
	ExpiresAt string `json:"expires_at,omitempty"`
	// Workspaces restricts the token to these workspace ids (empty = all).
	Workspaces []string `json:"workspaces,omitempty"`
	TokenIdentity
}

// TokenIdentity is who operates a token (see Principal.Owner, Principal.Kind and
// Principal.PresenceOnly), and — after WS-N13 — which principal delegated it and the
// capability scope that parent granted.
type TokenIdentity struct {
	Owner        string `json:"owner,omitempty"`
	Kind         string `json:"kind,omitempty"`
	PresenceOnly bool   `json:"presence_only,omitempty"`
	// DelegatedBy names the parent principal that delegated this token; Capabilities
	// is the role scope it granted (see Principal.DelegatedBy). Both empty for an
	// ordinary token, so direct calls are unchanged.
	DelegatedBy  string   `json:"delegated_by,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Principal kinds.
const (
	PrincipalAgent = "agent"
	PrincipalHuman = "human"
)

// normalize defaults the identity of token id and validates it.
func (ti TokenIdentity) normalize(id string) (TokenIdentity, error) {
	ti.Owner = fallbackString(strings.TrimSpace(ti.Owner), id)
	ti.Kind = fallbackString(strings.ToLower(strings.TrimSpace(ti.Kind)), PrincipalAgent)
	if err := validateSafeID("owner", ti.Owner); err != nil {
		return TokenIdentity{}, err
	}
	if ti.Kind != PrincipalAgent && ti.Kind != PrincipalHuman {
		return TokenIdentity{}, fmt.Errorf("kind %q is not agent or human: %w", ti.Kind, ErrInvalidInput)
	}
	if ti.PresenceOnly && ti.Kind != PrincipalHuman {
		return TokenIdentity{}, fmt.Errorf("a presence-only token is typed by a human, so its kind is human: %w", ErrInvalidInput)
	}
	ti.DelegatedBy = strings.TrimSpace(ti.DelegatedBy)
	if err := validCapabilities(ti.Capabilities); err != nil {
		return TokenIdentity{}, err
	}
	ti.Capabilities = cleanCapabilities(ti.Capabilities)
	if ti.DelegatedBy != "" {
		for _, c := range ti.Capabilities {
			if nonDelegableRoles[c] {
				return TokenIdentity{}, fmt.Errorf("a delegation cannot grant %q: approval and operator capabilities are never inherited (WS-N13): %w",
					c, ErrInvalidInput)
			}
		}
	}
	switch {
	case len(ti.Capabilities) > 0 && ti.DelegatedBy == "":
		return TokenIdentity{}, fmt.Errorf("capabilities need delegated_by (a delegation is explicit; there is no default identity inference): %w", ErrInvalidInput)
	case ti.DelegatedBy != "" && sameOwner(ti.DelegatedBy, id):
		// A principal cannot delegate to itself: the delegate must be a distinct
		// principal, or "a delegated agent cannot self-verify" means nothing. (Its owner
		// MAY be the parent: a delegate is operated by the principal that delegated it.)
		// The comparison is case-insensitive, like the parent lookup, so re-minting an
		// existing id in another case cannot smuggle a self-delegation through.
		return TokenIdentity{}, fmt.Errorf("a principal cannot delegate to itself (%q): %w", ti.DelegatedBy, ErrInvalidInput)
	case ti.DelegatedBy != "":
		if err := validateSafeID("delegated_by", ti.DelegatedBy); err != nil {
			return TokenIdentity{}, err
		}
	}
	return ti, nil
}

// nonDelegableRoles are the roles a delegation may never grant (WS-N13, OQ-N13 default:
// approval is never inherited). An approval needs the human's own token, and an operator
// capability may configure the deployment itself, so neither is a capability a parent
// can hand to a delegate. The route gates keep asking for these roles; a delegate simply
// never holds them.
var nonDelegableRoles = map[string]bool{RoleAdmin: true, RoleHumanApprover: true}

// cleanCapabilities trims, validates and de-duplicates a granted capability scope in
// canonical role order. An unknown capability is refused earlier, in validCapabilities,
// so a typo cannot widen a delegation.
func cleanCapabilities(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, part := range in {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		// validCapabilities has already refused an unknown name; a record loaded from
		// disk skips that check, so one is dropped here rather than granted.
		for _, granted := range roleGrants[p] {
			seen[granted] = true
		}
	}
	out := make([]string, 0, len(seen))
	for _, r := range roleOrder {
		if seen[r] {
			out = append(out, r)
		}
	}
	return out
}

// validCapabilities refuses a capability scope naming anything that is not a role, so a
// mint answers "capability %q is not a role" instead of recording a name that silently
// grants nothing (a scope that would then fail the role-fit check for the wrong reason).
func validCapabilities(in []string) error {
	for _, part := range in {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		if _, ok := roleGrants[p]; !ok {
			return fmt.Errorf("capability %q is not a role: %w", part, ErrInvalidInput)
		}
	}
	return nil
}

// principal is the identity a stored token resolves to. A record written before owners
// existed is its own owner, of kind agent. A delegated record's roles never exceed the
// capability scope its parent granted (WS-N13): a hand-edited record wider than the
// grant resolves capped and is marked DelegationExceeded, and the auth middleware
// refuses such a token rather than serve it with widened access.
func (r tokenRecord) principal() Principal {
	p := newPrincipal(r.ID, fallbackString(r.Role, roleAgent), slices.Clone(r.Workspaces))
	p.Owner = fallbackString(r.Owner, p.Owner)
	p.Kind = fallbackString(r.Kind, p.Kind)
	p.PresenceOnly = r.PresenceOnly
	p.DelegatedBy = strings.TrimSpace(r.DelegatedBy)
	p.Capabilities = slices.Clone(r.Capabilities)
	if p.DelegatedBy != "" {
		capped, exceeded := capRoles(p.Role, p.Capabilities)
		p.Role, p.Roles = capped, ExpandRoles(capped)
		p.DelegationExceeded = exceeded
	}
	return p
}

// capRoles narrows a role spec to the capabilities a parent granted and reports whether
// anything was dropped. Capabilities name roles (a spec expands to the roles it holds),
// so a delegate never holds more than its grant, and a non-delegable role (admin,
// human-approver) is dropped even when a hand-edited record or capability scope names it.
func capRoles(spec string, capabilities []string) (string, bool) {
	granted := map[string]bool{}
	for _, r := range capabilities {
		if !nonDelegableRoles[r] {
			granted[r] = true
		}
	}
	kept := make([]string, 0, len(granted))
	for _, r := range ExpandRoles(spec) {
		if granted[r] {
			kept = append(kept, r)
		}
	}
	// Roles are hierarchical (proposer and verifier imply reader, human-approver does
	// not). ExpandRoles already returns the full closed set, so an intersect is enough.
	capped, err := ParseRoleSpec(strings.Join(kept, "+"))
	if err != nil || len(kept) == 0 {
		capped = roleReadonly // no capability left: least privilege, never zero access to a broken spec
	}
	return capped, len(kept) != len(ExpandRoles(spec))
}

// tokenExpired reports whether an RFC3339 ExpiresAt is set and in the past. A
// malformed timestamp is treated as expired (fail closed).
func tokenExpired(expiresAt string) bool {
	expiresAt = strings.TrimSpace(expiresAt)
	if expiresAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		// also accept the RFC3339Nano that nowUTC emits
		if t, err = time.Parse(time.RFC3339Nano, expiresAt); err != nil {
			return true // unparseable expiry → reject, don't fail open
		}
	}
	return time.Now().UTC().After(t)
}

func tokensPath(dataDir string) string { return filepath.Join(dataDir, "agent_tokens.json") }

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func loadTokenRecords(dataDir string) ([]tokenRecord, error) {
	var recs []tokenRecord
	if err := readJSON(tokensPath(dataDir), &recs); err != nil {
		if os.IsNotExist(err) {
			return []tokenRecord{}, nil
		}
		return nil, err
	}
	return recs, nil
}

// credential is one resolvable bearer credential: the SHA-256 of the raw token and
// the principal it stands for.
type credential struct {
	digest    [sha256.Size]byte
	principal Principal
	expiresAt string
}

func newPrincipal(id, roleSpec string, workspaces []string) Principal {
	return Principal{ID: id, Role: roleSpec, Roles: ExpandRoles(roleSpec), Workspaces: workspaces, Owner: id, Kind: PrincipalAgent}
}

// Token store cache (PAR-SEC-07). The auth middleware resolves a token on every
// request; the store is parsed once and reused while the file keeps the same
// identity (inode), modification time and size. A file whose mtime is within
// tokenCacheRacyWindow of the load is re-read next time, so a same-size rewrite
// inside one timestamp tick is still seen. Mint, rotate and revoke drop the entry
// explicitly after their write.

const tokenCacheRacyWindow = 2 * time.Second

type tokenFileCache struct {
	info     os.FileInfo // nil: the file was absent
	loadedAt time.Time
	recs     []tokenRecord
	creds    []credential
	err      error
}

var (
	tokenCacheMu sync.Mutex
	tokenCache   = map[string]*tokenFileCache{}
	// tokenStoreParses counts reads of the token file from disk (tests).
	tokenStoreParses atomic.Int64
)

// cachedTokenStore returns the parsed token file, re-reading it only when the file
// changed. An unreadable or corrupt store returns its error (callers fail closed).
func cachedTokenStore(dataDir string) (*tokenFileCache, error) {
	path := tokensPath(dataDir)
	info, statErr := os.Stat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, statErr
	}
	tokenCacheMu.Lock()
	defer tokenCacheMu.Unlock()
	c := tokenCache[path]
	if statErr != nil { // absent file: no file-backed tokens
		if c == nil || c.info != nil {
			c = &tokenFileCache{loadedAt: time.Now()}
			tokenCache[path] = c
		}
		return c, nil
	}
	if c != nil && c.info != nil && os.SameFile(c.info, info) && c.info.ModTime().Equal(info.ModTime()) &&
		c.info.Size() == info.Size() && c.loadedAt.Sub(info.ModTime()) > tokenCacheRacyWindow {
		return c, c.err
	}
	tokenStoreParses.Add(1)
	recs, err := loadTokenRecords(dataDir)
	c = &tokenFileCache{info: info, loadedAt: time.Now(), recs: recs, err: err}
	for _, r := range recs {
		raw, derr := hex.DecodeString(r.TokenSHA256)
		if derr != nil || len(raw) != sha256.Size {
			continue // a malformed digest can never match
		}
		cred := credential{principal: r.principal(), expiresAt: r.ExpiresAt}
		copy(cred.digest[:], raw)
		c.creds = append(c.creds, cred)
	}
	tokenCache[path] = c
	return c, err
}

// invalidateTokenCache drops the cached store after a mint, rotate or revoke.
func invalidateTokenCache(dataDir string) {
	tokenCacheMu.Lock()
	delete(tokenCache, tokensPath(dataDir))
	tokenCacheMu.Unlock()
}

// envCredentials caches the parse of XMUSTARD_AUTH_TOKENS by its raw value.
var envCredentials struct {
	sync.Mutex
	raw   string
	creds []credential
}

// envTokenCredentials parses XMUSTARD_AUTH_TOKENS="id:role:rawtoken,..." (the raw
// tokens are hashed in memory and never persisted). role may be a "+"-joined spec.
func envTokenCredentials() []credential {
	raw := strings.TrimSpace(os.Getenv("XMUSTARD_AUTH_TOKENS"))
	envCredentials.Lock()
	defer envCredentials.Unlock()
	if raw == envCredentials.raw {
		return envCredentials.creds
	}
	var creds []credential
	for _, item := range strings.Split(raw, ",") {
		parts := strings.SplitN(strings.TrimSpace(item), ":", 3)
		if len(parts) != 3 {
			continue
		}
		id, role, tok := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), parts[2]
		// Require a minimum token length to resist brute-force guessing.
		if id == "" || len(strings.TrimSpace(tok)) < 24 {
			continue
		}
		creds = append(creds, credential{digest: sha256.Sum256([]byte(tok)), principal: newPrincipal(id, normalizeRole(role), nil)})
	}
	envCredentials.raw, envCredentials.creds = raw, creds
	return creds
}

// normalizeRole maps an env role spec to a valid one. A blank role is the historical
// "agent"; an unknown one becomes the least-privileged "readonly", so a typo in
// XMUSTARD_AUTH_TOKENS can't mint an unconstrained principal.
func normalizeRole(role string) string {
	spec, err := ParseRoleSpec(role)
	if err != nil {
		return roleReadonly
	}
	return spec
}

// HasAuthConfigured reports whether any tokens exist (file or env) — i.e. whether
// auth should be enforced in "auto" mode. Fails CLOSED: if the token store exists
// but can't be read/parsed (corruption, bad perms), it returns true so a damaged
// file can't silently disable auth and open every admin gate. A genuinely-absent
// file (os.IsNotExist) correctly reports false.
func HasAuthConfigured(dataDir string) bool {
	if len(envTokenCredentials()) > 0 {
		return true
	}
	store, err := cachedTokenStore(dataDir)
	if err != nil {
		return true // unreadable token store → assume auth is configured (fail closed)
	}
	return len(store.recs) > 0
}

// ResolveToken returns the Principal for a raw bearer token, or nil if unknown.
func ResolveToken(dataDir, raw string) *Principal {
	p, _ := ResolveAuth(dataDir, raw)
	return p
}

// digestCompare is the comparison matchCredential applies to every credential. It
// is a variable only so a test can count the comparisons.
var digestCompare = subtle.ConstantTimeCompare

// matchCredential compares digest against every credential in constant time per
// comparison and without stopping at a match, and returns the first match.
func matchCredential(creds []credential, digest [sha256.Size]byte) *credential {
	var found *credential
	for i := range creds {
		if digestCompare(creds[i].digest[:], digest[:]) == 1 && found == nil {
			found = &creds[i]
		}
	}
	return found
}

// ResolveAuth resolves a bearer token AND reports whether auth is configured, from
// one (cached) view of the token store — the auth middleware needs both on every
// request. An unreadable store fails CLOSED (configured=true), matching
// HasAuthConfigured. Env credentials take precedence over file-backed ones.
func ResolveAuth(dataDir, raw string) (principal *Principal, configured bool) {
	env := envTokenCredentials()
	store, err := cachedTokenStore(dataDir)
	var file []credential
	if err != nil {
		configured = true // unreadable token store → assume configured (fail closed)
	} else {
		file = store.creds
		configured = len(env) > 0 || len(store.recs) > 0
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, configured
	}
	digest := sha256.Sum256([]byte(raw))
	envHit := matchCredential(env, digest)
	fileHit := matchCredential(file, digest)
	switch {
	case envHit != nil:
		return clonePrincipal(envHit.principal), configured
	case fileHit != nil && !tokenExpired(fileHit.expiresAt):
		return clonePrincipal(fileHit.principal), configured
	}
	return nil, configured // unknown, or known but expired
}

// clonePrincipal copies a cached principal so a caller cannot mutate the cache.
func clonePrincipal(p Principal) *Principal {
	p.Roles = slices.Clone(p.Roles)
	p.Workspaces = slices.Clone(p.Workspaces)
	return &p
}

// MintToken generates a non-expiring token for (id, role). See MintTokenTTL.
func MintToken(dataDir, id, role string) (string, error) {
	return MintTokenTTL(dataDir, id, role, 0)
}

// GenerateToken returns a random bearer secret without creating or modifying a principal.
func GenerateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "xmt_" + base64.RawURLEncoding.EncodeToString(buf), nil
}

// RotateTokenPreservingClaims replaces the secret for an existing principal without
// changing its role, workspace scope, identity, or lifetime policy. Expiring tokens
// receive the same lifetime from rotation time; malformed lifetime metadata fails closed.
func RotateTokenPreservingClaims(dataDir, id string) (string, error) {
	id = strings.TrimSpace(id)
	if err := validateSafeID("token", id); err != nil {
		return "", fmt.Errorf("token id must be alphanumeric/._-: %w", err)
	}
	unlock, err := lockTokenStore(dataDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	recs, err := loadTokenRecords(dataDir)
	if err != nil {
		return "", err
	}
	for _, rec := range recs {
		if rec.ID != id {
			continue
		}
		ttl := 0
		if rec.ExpiresAt != "" {
			created, createdErr := time.Parse(time.RFC3339Nano, rec.CreatedAt)
			expires, expiresErr := time.Parse(time.RFC3339Nano, rec.ExpiresAt)
			if createdErr != nil || expiresErr != nil || !expires.After(created) {
				return "", fmt.Errorf("token %q has invalid expiry metadata", id)
			}
			// Minted lifetimes are whole seconds. Round up old records whose
			// timestamps straddle the two clock reads by a fraction of a second.
			delta := expires.Sub(created)
			ttl = int(delta / time.Second)
			if delta%time.Second != 0 {
				ttl++
			}
		}
		role := rec.Role
		if err := validateMintInputs(&id, &role, ttl); err != nil {
			return "", fmt.Errorf("token %q cannot be safely rotated: %w", id, err)
		}
		identity, err := (TokenIdentity{Owner: rec.Owner, Kind: rec.Kind, PresenceOnly: rec.PresenceOnly,
			DelegatedBy: rec.DelegatedBy, Capabilities: slices.Clone(rec.Capabilities)}).normalize(id)
		if err != nil {
			return "", fmt.Errorf("token %q has invalid identity claims: %w", id, err)
		}
		return mintTokenLocked(dataDir, rec.ID, role, ttl, slices.Clone(rec.Workspaces), identity)
	}
	return "", fmt.Errorf("token %q does not exist", id)
}

// MintTokenTTL generates a token for (id, role), stores its hash, and returns the
// raw token once. Re-minting for an existing id replaces its token. ttlSeconds > 0
// sets an expiry (enforced in ResolveToken); 0 means the token never expires.
// validateMintInputs normalizes and validates id/role/ttl in place.
func validateMintInputs(id, role *string, ttlSeconds int) error {
	*id = strings.TrimSpace(*id)
	if err := validateSafeID("token", *id); err != nil {
		return fmt.Errorf("token id must be alphanumeric/._-: %w", err)
	}
	if IsOpenModeIdentity(*id) {
		// Every unauthenticated open-mode caller is this identity, so a principal
		// minted under it would pass as the author of all open-mode memory.
		return fmt.Errorf("token id %q is reserved for open mode", *id)
	}
	spec, err := ParseRoleSpec(*role)
	if err != nil {
		return err
	}
	*role = spec
	if ttlSeconds < 0 || ttlSeconds > maxTTLSeconds {
		return fmt.Errorf("ttl_seconds must be between 0 and %d", maxTTLSeconds)
	}
	return nil
}

func MintTokenTTL(dataDir, id, role string, ttlSeconds int) (string, error) {
	if err := validateMintInputs(&id, &role, ttlSeconds); err != nil {
		return "", err
	}
	unlock, err := lockTokenStore(dataDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	return mintTokenLocked(dataDir, id, role, ttlSeconds, nil, TokenIdentity{Owner: id, Kind: PrincipalAgent})
}

// MintScopedToken mints a token confined to the given workspace ids (empty = all).
func MintScopedToken(dataDir, id, role string, ttlSeconds int, workspaces []string) (string, error) {
	return MintIdentityToken(dataDir, id, role, ttlSeconds, workspaces, TokenIdentity{})
}

// MintIdentityToken mints a scoped token operated by ident's owner and kind (empty
// fields default to the token id and agent).
func MintIdentityToken(dataDir, id, role string, ttlSeconds int, workspaces []string, ident TokenIdentity) (string, error) {
	if err := validateMintInputs(&id, &role, ttlSeconds); err != nil {
		return "", err
	}
	ident, err := ident.normalize(id)
	if err != nil {
		return "", err
	}
	unlock, err := lockTokenStore(dataDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	// The delegation is validated under the same lock as the write, so the parent it
	// names cannot be revoked or re-minted between the check and the mint.
	if err := validateDelegation(dataDir, id, role, ident); err != nil {
		return "", err
	}
	return mintTokenLocked(dataDir, id, role, ttlSeconds, workspaces, ident)
}

// validateDelegation enforces WS-N13 at mint time: a delegation names an existing, other,
// undelegated principal as its parent (an explicit claim; there is no default identity
// inference), the delegate's roles fit the capability scope the parent grants, and every
// capability is one the parent itself holds. Approval and operator capabilities are not
// delegable at all (normalize refuses them). An ordinary token is untouched.
//
// The caller MUST hold lockTokenStore, so the parent it reads is the store the mint then
// writes.
func validateDelegation(dataDir, id, role string, ident TokenIdentity) error {
	if ident.DelegatedBy == "" {
		return nil
	}
	parent, known := delegationParent(dataDir, ident.DelegatedBy)
	if !known {
		return fmt.Errorf("delegated_by %q names no principal; delegation is explicit and never inferred: %w",
			ident.DelegatedBy, ErrInvalidInput)
	}
	if sameOwner(parent.ID, id) {
		return fmt.Errorf("a principal cannot delegate to itself: %w", ErrInvalidInput)
	}
	if parent.DelegatedBy != "" {
		// One level only: a parent that is itself a delegate would make the lineage
		// transitive, and a grandchild could verify through the root. Refusing it here
		// keeps every guard's one-parent comparison exact.
		return fmt.Errorf("delegated_by %q is itself a delegate; delegation is one level and never chained: %w",
			ident.DelegatedBy, ErrInvalidInput)
	}
	held := parent.RoleSet()
	for _, c := range ident.Capabilities {
		if !slices.Contains(held, c) {
			return fmt.Errorf("capability %q is not one the parent %q holds (%s): a parent cannot grant what it does not have: %w",
				c, parent.ID, strings.Join(held, ", "), ErrInvalidInput)
		}
	}
	if _, exceeded := capRoles(role, ident.Capabilities); exceeded {
		return fmt.Errorf("delegated roles %q exceed the capability scope %q: %w", role,
			strings.Join(ident.Capabilities, "+"), ErrInvalidInput)
	}
	return nil
}

// delegationParent resolves a named parent principal from the token store as it is on
// disk (not the cache), because the caller holds lockTokenStore; environment tokens are
// static and answer after it, as ListPrincipals order gives. An unreadable store answers
// not-found, so a mint fails closed rather than delegating from a record it could not read.
func delegationParent(dataDir, id string) (Principal, bool) {
	if recs, err := loadTokenRecords(dataDir); err == nil {
		for _, r := range recs {
			if sameOwner(r.ID, id) {
				return r.principal(), true
			}
		}
	}
	for _, c := range envTokenCredentials() {
		if sameOwner(c.principal.ID, id) {
			return *clonePrincipal(c.principal), true
		}
	}
	return Principal{}, false
}

// mintTokenLocked does the load-modify-write; the caller MUST hold lockTokenStore.
func mintTokenLocked(dataDir, id, role string, ttlSeconds int, workspaces []string, ident TokenIdentity) (string, error) {
	raw, err := GenerateToken()
	if err != nil {
		return "", err
	}
	recs, err := loadTokenRecords(dataDir)
	if err != nil {
		return "", err
	}
	next := make([]tokenRecord, 0, len(recs)+1)
	for _, r := range recs {
		if r.ID != id {
			next = append(next, r)
		}
	}
	createdAt := time.Now().UTC()
	expiresAt := ""
	if ttlSeconds > 0 {
		expiresAt = createdAt.Add(time.Duration(ttlSeconds) * time.Second).Format(time.RFC3339Nano)
	}
	next = append(next, tokenRecord{
		ID:          id,
		Role:        role,
		TokenSHA256: hashToken(raw),
		CreatedAt:   createdAt.Format(time.RFC3339Nano),
		ExpiresAt:   expiresAt,
		Workspaces:  workspaces,
		// Only an owner other than the id itself is written, so stored records stay
		// as they were for tokens that never set one. A delegation is written as given
		// (its normalized capabilities), so rotation can re-apply it.
		TokenIdentity: TokenIdentity{Owner: stripDefault(ident.Owner, id), Kind: stripDefault(ident.Kind, PrincipalAgent),
			PresenceOnly: ident.PresenceOnly, DelegatedBy: ident.DelegatedBy, Capabilities: ident.Capabilities},
	})
	if err := writeJSON(tokensPath(dataDir), next); err != nil {
		return "", err
	}
	invalidateTokenCache(dataDir)
	return raw, nil
}

// RotateToken issues a NEW secret for an existing principal, preserving its role,
// and invalidates the old secret (the old hash is overwritten). ttlSeconds applies
// to the new token. Errors with os.ErrNotExist if the id has no file-backed token
// (env-configured principals are static and cannot be rotated/revoked — manage them
// via the XMUSTARD_AUTH_TOKENS env var). The lookup and re-mint run under one lock
// so a concurrent revoke/mint can't race the rotation.
func RotateToken(dataDir, id string, ttlSeconds int) (string, error) {
	id = strings.TrimSpace(id)
	if ttlSeconds < 0 || ttlSeconds > maxTTLSeconds {
		return "", fmt.Errorf("ttl_seconds must be between 0 and %d", maxTTLSeconds)
	}
	unlock, err := lockTokenStore(dataDir)
	if err != nil {
		return "", err
	}
	defer unlock()
	recs, err := loadTokenRecords(dataDir)
	if err != nil {
		return "", err
	}
	for _, r := range recs {
		if r.ID == id {
			// preserve the role, workspace scope, identity and delegation across rotation
			p := r.principal()
			return mintTokenLocked(dataDir, id, p.Role, ttlSeconds, r.Workspaces,
				TokenIdentity{Owner: p.Owner, Kind: p.Kind, PresenceOnly: p.PresenceOnly,
					DelegatedBy: p.DelegatedBy, Capabilities: slices.Clone(p.Capabilities)})
		}
	}
	return "", os.ErrNotExist
}

// ListPrincipals returns the configured principals and their roles (no secrets).
func ListPrincipals(dataDir string) []Principal {
	seen := map[string]Principal{}
	for _, c := range envTokenCredentials() {
		seen[c.principal.ID] = *clonePrincipal(c.principal)
	}
	if store, err := cachedTokenStore(dataDir); err == nil {
		for _, r := range store.recs {
			seen[r.ID] = r.principal()
		}
	}
	out := make([]Principal, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// PrincipalOwner is who operates principal id: its token's owner, or id itself when
// the token records none or is gone (a revoked author still owns what it wrote).
func PrincipalOwner(dataDir, id string) string {
	for _, p := range ListPrincipals(dataDir) {
		if p.ID == id {
			return fallbackString(p.Owner, id)
		}
	}
	return id
}

// RevokeToken removes a principal's token. Holds lockTokenStore across the
// load-modify-write so a concurrent mint/rotate can't resurrect the revoked token.
func RevokeToken(dataDir, id string) error {
	unlock, err := lockTokenStore(dataDir)
	if err != nil {
		return err
	}
	defer unlock()
	recs, err := loadTokenRecords(dataDir)
	if err != nil {
		return err
	}
	next := make([]tokenRecord, 0, len(recs))
	found := false
	for _, r := range recs {
		if r.ID == id {
			found = true
			continue
		}
		next = append(next, r)
	}
	if !found {
		return os.ErrNotExist
	}
	if err := writeJSON(tokensPath(dataDir), next); err != nil {
		return err
	}
	invalidateTokenCache(dataDir)
	return nil
}

// stripDefault is "" when v is the default def, so a default is never stored.
func stripDefault(v, def string) string {
	if v == def {
		return ""
	}
	return v
}
