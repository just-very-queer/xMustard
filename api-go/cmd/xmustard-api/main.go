package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"xmustard/api-go/internal/budget"
	"xmustard/api-go/internal/rustcore"
	"xmustard/api-go/internal/workspaceops"
)

func parseRotateTokenArgs(args []string) (id, dataDir string, ok bool) {
	if len(args) != 5 || args[1] != "rotate-token" || args[3] != "--data-dir" ||
		args[4] != strings.TrimSpace(args[4]) || !filepath.IsAbs(args[4]) {
		return "", "", false
	}
	return args[2], args[4], true
}

func main() {
	// Recovery rotates the stored secret without changing the principal's claims.
	if len(os.Args) > 1 && os.Args[1] == "rotate-token" {
		id, dataDir, ok := parseRotateTokenArgs(os.Args)
		if !ok {
			fmt.Fprintln(os.Stderr, "usage: xmustard-api rotate-token <id> --data-dir <absolute-running-api-data-dir>")
			os.Exit(2)
		}
		raw, err := workspaceops.RotateTokenPreservingClaims(dataDir, id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(raw)
		return
	}
	// Generate a secret for an environment-backed principal without touching the token store.
	if len(os.Args) > 1 && os.Args[1] == "generate-token" {
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: xmustard-api generate-token")
			os.Exit(2)
		}
		raw, err := workspaceops.GenerateToken()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(raw)
		return
	}
	// `xmustard-api mint-token <id> [role]` mints a bearer token (local file access,
	// no server needed) — the bootstrap path for the first admin token.
	if len(os.Args) > 1 && os.Args[1] == "mint-token" {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: xmustard-api mint-token <id> [role[+role...]]")
			fmt.Fprintln(os.Stderr, "roles: admin human-approver indexer verifier proposer reader; legacy agent (proposer+verifier) and readonly (reader)")
			os.Exit(2)
		}
		role := "agent"
		if len(os.Args) > 3 {
			role = os.Args[3]
		}
		raw, err := workspaceops.MintToken(loadConfig().dataDir, os.Args[2], role)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(raw)
		return
	}

	if err := prepareDaemon(); err != nil { // log file, env hygiene (daemon_lifecycle.go)
		log.Fatal(err)
	}
	cfg := loadConfig()
	activated, err := adoptActivatedSocket(&cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := validateStartup(cfg); err != nil {
		log.Fatal(err)
	}
	publishOwner, unlockDataDir, err := lockAPIDataDir(cfg.dataDir)
	if errors.Is(err, errAPIAlreadyRunning) {
		// Exit cleanly: launchd's KeepAlive {SuccessfulExit: false} and systemd's
		// Restart=on-failure relaunch only a failed exit, so a duplicate never loops.
		log.Printf("another instance owns this data directory; exiting")
		os.Exit(0)
	}
	if err != nil {
		log.Fatal(err)
	}
	defer unlockDataDir()
	ln, err := listen(cfg, activated)
	if err != nil {
		log.Fatal(err)
	}
	listenerPort := ln.Addr().(*net.TCPAddr).Port
	if err := publishOwner(listenerPort); err != nil {
		_ = ln.Close()
		log.Fatal(err)
	}
	applyRuntimeHygiene()
	// Every request context derives from baseCtx, which shutdown cancels after the
	// bounded drain so in-flight helper children end with the API.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	// the watcher's changed paths are looked up in memory's anchor index (WS-28)
	workspaceops.ObserveIndexedPaths(workspaceops.InvalidateWatchedRoot(baseCtx, cfg.dataDir))
	srv := &http.Server{
		Addr:        cfg.addr(),
		Handler:     buildHandler(cfg, newAPIHandlerWithConfig(cfg)),
		BaseContext: func(net.Listener) context.Context { return baseCtx },
		// Bound slow/oversized clients so a few connections can't pin goroutines/FDs
		// (XM-NEW-019). Read/Write are generous because agent runs can be long, but
		// header + idle timeouts defeat slowloris and leaked keep-alives.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second,
		WriteTimeout:      300 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	// Graceful shutdown on SIGINT/SIGTERM. main owns the join: ListenAndServe returns
	// as soon as Shutdown closes the listener, so main must wait for the drain below
	// (interrupted-run persistence, worker/terminal teardown, service close) to finish
	// before the process exits.
	shutdownDone := make(chan struct{})
	// Registered before serving, not in the goroutine: a service manager may stop the
	// daemon as soon as it answers, and a SIGTERM that beat the goroutine to Notify
	// would kill it without the drain.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer close(shutdownDone)
		<-sigCh
		log.Printf("shutdown: signal received; draining")
		ctx, cancel := context.WithTimeout(context.Background(), cfg.shutdownDrain)
		defer cancel()
		// 1. stop admissions + drain in-flight HTTP (bounded), then cancel every
		//    request context and kill owned helper children still running: they are
		//    in their own process groups and would otherwise outlive the API.
		_ = srv.Shutdown(ctx)
		cancelBase()
		if n := rustcore.KillActiveChildren(); n > 0 {
			log.Printf("shutdown: killed %d in-flight helper children", n)
		}
		// 2. workload-aware drain: persist+reap runs, close terminals, flush the PG
		//    mirror — bounded so a stuck flush can't wedge exit.
		done := make(chan struct{})
		go func() {
			workspaceops.ShutdownInFlight(cfg.dataDir)
			close(done)
		}()
		select {
		case <-done:
			log.Printf("shutdown: in-flight work drained")
		case <-time.After(10 * time.Second):
			log.Printf("shutdown: in-flight drain exceeded budget; closing anyway")
		}
		// 3. close services.
		workspaceops.ClosePgPool()
		log.Printf("shutdown: services closed")
	}()
	go serveHookSocket(srv.Handler) // the static hook client's Unix socket (WS-23)
	log.Printf("xmustard api-go listening on %s (tls=%v)", cfg.addr(), cfg.hasTLS())
	go checkStoreAtStart(baseCtx, cfg.dataDir)
	var serveErr error
	if cfg.hasTLS() {
		serveErr = srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKey)
	} else {
		serveErr = srv.Serve(ln)
	}
	if serveErr != nil && serveErr != http.ErrServerClosed {
		log.Fatal(serveErr)
	}
	<-shutdownDone
	// per-process high-water of waited-for children (diagnostic, not a tree peak)
	log.Printf("shutdown: %s", childHighWater())
	log.Printf("shutdown: complete")
}

// buildHandler wraps the route table in the configured middleware stack:
// exposure (host/origin/query credentials) → body limit → auth → route gates
// (newAPIHandlerFor) → evidence delivery → handlers. The loaded config is installed on
// every request (withConfig, innermost, just outside the route table), so a handler
// reads the one snapshot rather than the environment.
func buildHandler(c serverConfig, api http.Handler) http.Handler {
	c = c.normalized()
	handler := api
	if c.posture.platform() {
		log.Printf("surface: profile=platform — core and platform routes served (the UI needs this profile)")
	} else {
		log.Printf("surface: profile=core — nine tools, memory, evidence and auth only; platform routes 404 (XMUSTARD_PROFILE=platform serves them)")
	}
	if c.posture.ReadOnly {
		log.Printf("surface: READ-ONLY — mutating routes refused, write tools hidden")
	}
	logRegisterRoots(c.posture)
	if c.authMode != "off" {
		handler = authMiddleware(c, handler)
		if c.authMode == "required" || c.authConfigured {
			log.Printf("auth: ENFORCED (mode=%s, bearer token required)", c.authMode)
		} else {
			log.Printf("auth: open — no tokens configured (mode=%s); unauthenticated callers collapse to one identity. Mint a token to enforce.", c.authMode)
		}
	} else {
		log.Printf("auth: DISABLED (XMUSTARD_AUTH=off; loopback only)")
	}
	if c.authMode != "required" && !c.authConfigured {
		log.Printf("memory: open mode: every caller is the single identity %q, so no peer can verify a memory; `remember` promotes it at once, labelled verification_mode=%s. Mint one agent token per agent (xmustard-api mint-token <id> agent) for peer-verified memory.",
			workspaceops.OpenModeIdentity, workspaceops.VerificationSelfAssertedOpen)
	}
	// Cap every request body so a hostile/buggy client can't drive unbounded memory
	// by POSTing a huge payload — the HTTP analogue of the MCP stdio framing cap
	// (readBoundedLine). It applies before any handler reads the body.
	handler = bodyLimitMiddlewareFor(c, handler)
	// Outermost: refuse rebinding Hosts, cross-origin browsers and query-string keys
	// before any other work.
	return withLoopback(exposureMiddleware(c.posture, c.dataDir, handler))
}

// --- auth middleware + principal helpers ---

type ctxKey string

const principalCtxKey ctxKey = "principal"

// bearerTokenCtxKey holds the raw bearer token the caller authenticated with, so a
// handler that must re-prove the caller's credential to another component (the
// core's independent goal-approval check, WS-N27) can pass it through.
const bearerTokenCtxKey ctxKey = "bearer-token"

func bearerTokenFromContext(ctx context.Context) string {
	token, _ := ctx.Value(bearerTokenCtxKey).(string)
	return token
}

func principalFromContext(ctx context.Context) *workspaceops.Principal {
	p, _ := ctx.Value(principalCtxKey).(*workspaceops.Principal)
	return p
}

// requireRole enforces a role inside a handler (admin holds every role; the legacy
// "agent" gate means proposer). In open mode (no auth configured) it allows the
// operation locally; once auth is configured the middleware has already rejected
// unauthenticated requests. A denial names the missing role and is audited.
func requireRole(w http.ResponseWriter, r *http.Request, role string) bool {
	p := principalFromContext(r.Context())
	if p == nil {
		if !workspaceops.HasAuthConfigured(dataDirOf(r)) {
			return true
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return false
	}
	if need := workspaceops.GateRole(role); !p.Has(need) {
		denyMissingRole(w, r, p, need)
		return false
	}
	return true
}

// memoryCaller is who is acting on governed memory: an authenticated principal, or
// (open mode) the single identity every unauthenticated caller collapses to.
type memoryCaller struct {
	principal *workspaceops.Principal // nil in open mode
	openMode  bool
	// session and callID are the transport's provenance of the write (the MCP bridge
	// sends its session and the JSON-RPC id of the tool call).
	session, callID string
	// approval labels a human approver's write (human_presence.go); "" for anyone else.
	approval string
}

// id is the identity recorded as author/verifier. It is never caller-asserted.
func (c memoryCaller) id() string {
	if c.principal != nil {
		return c.principal.ID
	}
	return workspaceops.OpenModeIdentity
}

// actorOf is the caller's identity for a governance record (an audit event's actor).
// It is derived from the authenticated principal, never from a request body: open
// mode's single local identity, else the principal's id, and "" for the anonymous
// state XMUSTARD_AUTH=off leaves with tokens configured (whose role gates already
// refused every governance write).
func actorOf(r *http.Request) string {
	if p := principalFromContext(r.Context()); p != nil {
		return p.ID
	}
	if !workspaceops.HasAuthConfigured(dataDirOf(r)) {
		return workspaceops.OpenModeIdentity
	}
	return ""
}

// actor binds a memory write to the caller and marks whether it happened in open mode.
// For content edits an admin edits any entry, anyone else only entries they authored;
// the open-mode caller already passes every requireRole gate (it is the local
// operator), so it edits as admin.
func (c memoryCaller) actor() workspaceops.ContextActor {
	a := workspaceops.ContextActor{
		ID: c.id(), OpenMode: c.openMode,
		Admin:     c.openMode || c.principal.Has(workspaceops.RoleAdmin),
		Approver:  c.openMode || c.principal.Has(workspaceops.RoleHumanApprover),
		Verifier:  c.openMode || c.principal.Has(workspaceops.RoleVerifier),
		SessionID: c.session, CallID: c.callID, Approval: c.approval,
	}
	if c.principal != nil {
		a.Owner, a.Kind = c.principal.Owner, c.principal.Kind
		a.DelegatedBy = c.principal.DelegatedBy
		// Approval and operator capability are never inherited (WS-N13, OQ-N13
		// default): a delegate is never an approver or an admin, whatever its stored
		// record says, so a hand-edited role cannot sign through this path either. The
		// middleware already refuses a wider record; this keeps the actor honest on the
		// surfaces that build one directly.
		if a.DelegatedBy != "" {
			a.Approver, a.Admin = false, false
		}
	}
	return a
}

// requireMemoryCaller gates a governed-memory write on role (proposer to propose or
// edit, verifier to verify) and resolves the caller. requireRole admits an
// unauthenticated request only when no credentials are configured, so a nil principal
// here means open mode. A principal holding the reserved open-mode identity (an env
// token, or a token minted before the id was reserved) is refused, since it would pass
// as the author of every open-mode memory.
func requireMemoryCaller(w http.ResponseWriter, r *http.Request, role string) (memoryCaller, bool) {
	if !requireRole(w, r, role) {
		return memoryCaller{}, false
	}
	p := principalFromContext(r.Context())
	if p != nil && workspaceops.IsOpenModeIdentity(p.ID) {
		workspaceops.RecordAuthAudit(dataDirOf(r), workspaceops.AuthAuditEvent{
			Action: "denied", Actor: p.ID, Detail: "principal id is reserved for open mode",
			Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
		})
		writeJSON(w, http.StatusForbidden, map[string]any{"error": fmt.Sprintf("principal id %q is reserved for open mode; mint a token under another id", p.ID)})
		return memoryCaller{}, false
	}
	session, err := workspaceops.ProvenanceLabel("X-Xmustard-Session-Id", r.Header.Get("X-Xmustard-Session-Id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return memoryCaller{}, false
	}
	callID, err := workspaceops.ProvenanceLabel("X-Xmustard-Call-Id", r.Header.Get("X-Xmustard-Call-Id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return memoryCaller{}, false
	}
	return memoryCaller{principal: p, openMode: p == nil, session: session, callID: callID, approval: approvalLabel(r, p)}, true
}

// requireWellFormedJSON decodes a body that may be absent or blank (the handler then
// falls back to query params). A malformed body is a 400, never silently empty, and a
// body cut off at the size cap is a 413. Returns false once it has written the error.
func requireWellFormedJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return writeJSONBodyError(w, decodeOptionalJSONBody(r, dst))
}

// requireJSONBody is requireWellFormedJSON for a handler with no query fallback: an
// absent or blank body is a 400 too.
func requireJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	var raw json.RawMessage // left empty only by an absent or blank body
	err := decodeOptionalJSONBody(r, &raw)
	if err == nil && len(raw) == 0 {
		err = errors.New("request body is required")
	}
	if err == nil {
		err = json.Unmarshal(raw, dst)
	}
	return writeJSONBodyError(w, err)
}

// writeJSONBodyError maps a body read/decode error to 413 (cut off at the size cap) or
// 400, and reports whether the body was fine.
func writeJSONBodyError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return true
	}
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
		return false
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
	return false
}

// maxRequestBodyBytes bounds any single HTTP request body. ReadTimeout +
// MaxHeaderBytes bound time and headers only; without this a single multi-GB POST
// (e.g. to /context or /settings) is decoded into memory unbounded — the same OOM
// class the MCP framing path explicitly caps. Generous enough for real diagnostics/
// eval payloads; a body past the cap is cut off and the handler's decode surfaces a
// clean error (the malformed-body -> 400 path) instead of the server allocating.
// Loaded as config.maxBodyBytes (XMUSTARD_MAX_BODY_BYTES, default maxRequestBodyBytes).

// bodyBudgetThreshold: only requests declaring (or hiding, via chunked encoding) a
// body larger than this acquire an in-flight slot. Normal small requests — tool
// calls, memory proposals, run starts — are never throttled, and a long-running
// request with a tiny body never holds a slot. This targets the actual memory risk
// (large concurrent uploads) without affecting throughput.
const bodyBudgetThreshold = 1 << 20 // 1 MiB

// bodyLimitFor fixes the middleware's limits from one loaded config: the streaming
// admission cap is the configured XMUSTARD_MAX_BODY_BYTES, the reserved-body cap is
// budget.CapToPool of it, and the in-flight slot count is the configured
// XMUSTARD_MAX_INFLIGHT_BODIES. /api/health reports these same values, because they are
// fixed here when the handler is built and not re-read per request.
type bodyLimit struct {
	stream   int64         // admission cap for every body, streamed or reserved
	reserved int64         // cap for a body held in the transient pool
	slots    chan struct{} // in-flight slot semaphore
	ordinary int64         // reserved-limited ordinary body cap (health: request_body_cap_bytes)
	capture  int64         // min(stream, evidence store's per-original limit) (health: capture_body_cap_bytes)
}

// newBodyLimit fixes bodyLimit from c. The evidence store's per-original cap arrives
// separately because the store fixes it, not the middleware; health must report the
// lower of the two for a capture.
func newBodyLimit(c config, storeMaxOriginal int64) bodyLimit {
	return bodyLimit{
		stream:   c.maxBodyBytes,
		reserved: budget.CapToPool(c.maxBodyBytes),
		slots:    make(chan struct{}, c.maxInFlightBodies),
		ordinary: budget.CapToPool(c.maxBodyBytes),
		capture:  min(c.maxBodyBytes, storeMaxOriginal),
	}
}

// bodyLimitMiddlewareFor builds the body-limit middleware from the limits fixed when
// the config was loaded (see newBodyLimit), so health reports the same values.
func bodyLimitMiddlewareFor(c config, next http.Handler) http.Handler {
	return c.limits.middleware(next)
}

// middleware is the admission wrapper the API mounts. A body reserved in the transient
// pool can never exceed the pool, so its cap is the pool size (a permanent 413, not a
// retried 503). A body its handler streams to disk (streamsRequestBody) is never
// reserved, so it keeps the configured cap.
func (l bodyLimit) middleware(next http.Handler) http.Handler {
	streamLimit, reservedLimit, bodyInFlight := l.stream, l.reserved, l.slots
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every request gets a transient-byte ledger held until the handler returns
		// (deferred, so success, error, cancellation and panic all release it). Rust
		// captures and other streamed reads made under r.Context() reserve into it.
		scope := budget.NewScope(nil)
		defer scope.Close()
		r = r.WithContext(budget.WithScope(r.Context(), scope))
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		streams := streamsRequestBody(r)
		limit := reservedLimit
		if streams {
			limit = streamLimit
		}
		if r.ContentLength > limit {
			// permanently too large: 413, not a retryable overload
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if streams { // capped, but spooled to disk in O(window) by the handler
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > bodyBudgetThreshold || r.ContentLength < 0 {
			select {
			case bodyInFlight <- struct{}{}:
				defer func() { <-bodyInFlight }()
			case <-r.Context().Done():
				http.Error(w, "request cancelled while waiting for in-flight body budget", 499)
				return
			}
		}
		// Reserve the body before any handler reads it. A declared length is reserved
		// up front; an unknown (chunked) length is read here chunk by chunk under
		// admission, so a refusal is still a protocol-correct 503 (or 413 past the cap)
		// rather than a handler decode error.
		if r.ContentLength > 0 {
			if err := scope.Acquire(r.ContentLength); err != nil {
				writeOverloaded(w)
				return
			}
		} else if r.ContentLength < 0 {
			raw, err := budget.ReadAllAdmitted(scope, r.Body, int(limit))
			switch {
			case errors.Is(err, budget.ErrOverloaded):
				writeOverloaded(w)
				return
			case err != nil:
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			r.ContentLength = int64(len(raw))
		}
		next.ServeHTTP(w, r)
	})
}

// bodyLimitMiddleware is the direct-mount seam: a fixture that mounts only the body
// limit (no buildHandler) gets the limits from the process environment, loaded once.
func bodyLimitMiddleware(next http.Handler) http.Handler {
	return loadConfig().limits.middleware(next)
}

// writeOverloaded is the protocol-correct admission refusal: 503 + Retry-After.
func writeOverloaded(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": budget.ErrOverloaded.Error(), "overloaded": true})
}

const mcpAuthFailureMessage = "xMustard grounding is unavailable: this client could not authenticate. For a file-backed principal, rotate it with `xmustard-api rotate-token <id> --data-dir <absolute-running-api-data-dir>`, update XMUSTARD_API_TOKEN for this client, and restart it. For an XMUSTARD_AUTH_TOKENS principal, run `xmustard-api generate-token` (it does not modify the token store), replace that principal's `id:role:token` entry in the environment value supplied to the API service with the new secret, then restart the API. Removing the environment entry revokes that credential; an existing same-ID file record remains unchanged. Role and workspace-scope refusals require a suitably authorized principal; rotation cannot fix them."
const mcpPresenceOnlyMessage = "xMustard grounding is unavailable: this token is presence-only and is accepted only when typed at the xmustard-ops prompt. Do not rotate or export it as XMUSTARD_API_TOKEN; use a separate agent-readable bearer principal."

func authMiddleware(c serverConfig, next http.Handler) http.Handler {
	dataDir, mode := c.dataDir, c.authMode
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" { // health stays public for liveness probes
			next.ServeHTTP(w, r)
			return
		}
		token := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimPrefix(h, "Bearer ")
		}
		// single read of the token store yields both the principal and whether auth
		// is configured (was two reads per request).
		principal, configured := workspaceops.ResolveAuth(dataDir, token)
		enforce := mode == "required" || configured
		if enforce && principal == nil {
			workspaceops.RecordAuthAudit(dataDir, workspaceops.AuthAuditEvent{
				Action:     "denied",
				Actor:      "anonymous",
				Detail:     "missing/invalid/expired bearer token",
				Method:     r.Method,
				Path:       r.URL.Path,
				RemoteAddr: r.RemoteAddr,
			})
			message := "authentication required: provide Authorization: Bearer <token>"
			if r.URL.Path == "/mcp" {
				message = mcpAuthFailureMessage
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": message})
			return
		}
		// A presence-only token is typed at the xmustard-ops prompt, never sent as a
		// bearer token (WS-57): one that arrives here was read from somewhere else.
		if principal != nil && principal.PresenceOnly {
			workspaceops.RecordAuthAudit(dataDir, workspaceops.AuthAuditEvent{
				Action: "denied", Actor: principal.ID, Detail: "presence-only token presented as a bearer token",
				Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
			})
			message := "this token is presence-only: it is accepted only when typed at the xmustard-ops prompt, never as a bearer token"
			if r.URL.Path == "/mcp" {
				message = mcpPresenceOnlyMessage
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"reason": "presence_only_token", "error": message})
			return
		}
		// A reader-only principal's writes are refused by the route gate, which
		// names the missing role; every non-GET route needs more than reader
		// (TestNoWriteRouteGrantsReader).
		// workspace scope: a scoped (per-worker) token may only touch its workspaces.
		// Unscoped tokens (the default) are unrestricted, so this is backward-compatible.
		if principal != nil {
			if wsID := workspaceIDFromPath(r.URL.Path); wsID != "" && !principal.AllowsWorkspace(wsID) {
				workspaceops.RecordAuthAudit(dataDir, workspaceops.AuthAuditEvent{
					Action: "denied", Actor: principal.ID,
					Detail: "workspace " + wsID + " not in token scope",
					Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
				})
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "token not scoped to workspace " + wsID})
				return
			}
		}
		if principal == nil {
			next.ServeHTTP(w, r)
			return
		}
		// A delegated principal is a separate identity holding only the capability scope
		// its parent granted (WS-N13). A stored record wider than the grant resolves
		// capped and marked, and is refused here rather than served with widened access;
		// approval is never inherited from the parent either way.
		if principal.DelegationExceeded {
			workspaceops.RecordAuthAudit(dataDir, workspaceops.AuthAuditEvent{
				Action: workspaceops.ActionDelegationRefused, Actor: principal.ID,
				Detail: "delegated by " + principal.DelegatedBy + ": stored role exceeds the granted capability scope",
				Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
			})
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "delegated token is wider than the capability scope its parent granted",
				"reason": "delegation_refused"})
			return
		}
		ctx := context.WithValue(r.Context(), principalCtxKey, principal)
		if token != "" {
			// Keep the caller's credential for a component that re-proves it (the
			// core authenticates a goal approval against the same token store).
			ctx = context.WithValue(ctx, bearerTokenCtxKey, token)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireTerminalScope enforces that the authenticated principal may touch
// workspaceID. Terminal routes live under /api/terminal (outside /api/workspaces/),
// so the path-based middleware scope check (workspaceIDFromPath) never fires for
// them and a workspace-scoped token could otherwise open/read/write another
// workspace's shell by passing its workspace_id in the body/query (XM-PRO-001).
// Writes 400 on an empty id, 403 on an out-of-scope token; returns false if handled.
func requireTerminalScope(w http.ResponseWriter, r *http.Request, dataDir, workspaceID string) bool {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace_id is required"})
		return false
	}
	if !postureFrom(r).allowsWorkspace(workspaceID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "workspace " + workspaceID + " is not served by this deployment", "reason": "workspace_not_allowed"})
		return false
	}
	if p := principalFromContext(r.Context()); p != nil && !p.AllowsWorkspace(workspaceID) {
		workspaceops.RecordAuthAudit(dataDir, workspaceops.AuthAuditEvent{
			Action: "denied", Actor: p.ID,
			Detail: "workspace " + workspaceID + " not in token scope (terminal)",
			Method: r.Method, Path: r.URL.Path, RemoteAddr: r.RemoteAddr,
		})
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "token not scoped to workspace " + workspaceID})
		return false
	}
	return true
}

// httpStatusForClass maps a typed domain-error class to an HTTP status. Status now
// follows the error TYPE, not its English wording (XM-PRO-013).
func httpStatusForClass(c workspaceops.ErrorClass) int {
	switch c {
	case workspaceops.ClassInvalidInput:
		return http.StatusBadRequest
	case workspaceops.ClassNotFound:
		return http.StatusNotFound
	case workspaceops.ClassConflict:
		return http.StatusConflict
	case workspaceops.ClassUnavailable:
		return http.StatusServiceUnavailable
	case workspaceops.ClassForbidden:
		return http.StatusForbidden
	case workspaceops.ClassLocked:
		return http.StatusLocked // 423: another writer holds the state; retry once it releases (WS-N23)
	default:
		return http.StatusInternalServerError
	}
}

// respondError is the single error->HTTP mapper the per-handler substring classifiers
// converge on. A typed DomainError uses its class (and for the internal class the
// wrapped detail stays server-side); os.ErrNotExist -> 404; IsInvalidInput -> 400;
// anything else -> 500 with the raw message (the legacy fallback still being migrated).
func respondError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, budget.ErrOverloaded) {
		writeOverloaded(w)
		return
	}
	if de, ok := workspaceops.AsDomainError(err); ok {
		if de.Class == workspaceops.ClassInternal {
			log.Printf("internal error: %v", err) // detail logged, not disclosed
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
			return
		}
		writeJSON(w, httpStatusForClass(de.Class), map[string]any{"error": de.Public})
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Missing resource"})
		return
	}
	if workspaceops.IsInvalidInput(err) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
}

// workspaceIDFromPath extracts {id} from /api/workspaces/{id}/... ("" if not such a path).
// /api/workspaces/load is the registration route, not a workspace named "load"; its
// handler applies the token's workspace scope to the root being registered.
func workspaceIDFromPath(p string) string {
	const prefix = "/api/workspaces/"
	if !strings.HasPrefix(p, prefix) {
		return ""
	}
	rest := p[len(prefix):]
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	if rest == "load" {
		return ""
	}
	return rest
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	items := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			items = append(items, trimmed)
		}
	}
	if len(items) == 0 {
		return nil
	}
	return items
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	// Rust results arrive already encoded: write them as-is instead of re-encoding
	// (the encoder compacts into a second growing buffer — a full extra copy of
	// multi-MB results, measured as the API's retained-heap peak on the index step).
	if raw, ok := payload.(json.RawMessage); ok && json.Valid(raw) {
		w.WriteHeader(status)
		_, _ = w.Write(raw)
		_, _ = w.Write([]byte("\n"))
		return
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// maxRecallLimit caps a caller-supplied recall limit so the bounded path stays bounded.
const maxRecallLimit = 50
