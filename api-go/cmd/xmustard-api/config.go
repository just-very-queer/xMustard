package main

// Configuration surface (WS-48, PAR-RT-07). The environment inputs the API server
// reads for its own startup and request path are loaded here, once, into one config
// value: the keys in the table below, plus the evidence-store limits and the
// exposure posture this file names. Startup validates it in validateStartup;
// buildHandler threads it through the middleware stack and into the request context
// (withConfig), so a handler asks the loaded config (configOf) instead of re-reading
// the environment on every request. This is what replaces the scattered
// os.Getenv/envDefault reads the server used to make per call.
//
// Not every XMUSTARD_* variable the binary encounters is in this struct. These are
// read outside it today and are the WS-CFG code row's to unify:
//
//   - once at startup: XMUSTARD_LOG_FILE/_MAX_BYTES/_KEEP (daemon.LogConfig,
//     daemon_lifecycle.go) and XMUSTARD_HOOK_SOCKET (transport.SocketPath,
//     hooks_routes.go);
//   - per call, in the packages that own them: XMUSTARD_CORE_BIN and
//     XMUSTARD_CORE_WORKER (internal/rustcore), XMUSTARD_IDENTITY_CACHE_MS and
//     XMUSTARD_PG_DSN (internal/workspaceops), XMUSTARD_TRANSIENT_BYTE_BUDGET
//     (internal/budget), XMUSTARD_FEEDBACK_FLUSH_INTERVAL
//     (internal/workspaceops), and XMUSTARD_AUTH_TOKENS (sampled once per load
//     through workspaceops.HasAuthConfigured);
//   - in another binary: XMUSTARD_REGISTER_CWD_WHEN_ROOTS_UNKNOWN (the stdio shim
//     and mcpserver) and XMUSTARD_GIT_INDEX_READER (the Rust core).
//
// Precedence, highest first, and the only layers that exist today:
//
//  1. the environment (XMUSTARD_*), read once in loadConfig;
//  2. the compiled default named for each key in the table below.
//
// There is no file layer yet. xmustard.toml and settings.json (the WS-CFG row, which
// this struct unblocks) land above the environment when their spec is approved; until
// then a missing variable is the default and a malformed one follows the per-key rule
// named below. Nothing here is re-read after startup: a value a running process reads
// per request (the token store, the route gate table, workspace records) is not
// configuration.
//
// | Key                          | Environment                      | Default            | Malformed value                     |
// |------------------------------|----------------------------------|--------------------|-------------------------------------|
// | data dir                     | XMUSTARD_DATA_DIR                | ../backend/data    | used verbatim (a path, not a number)|
// | bind host                    | XMUSTARD_API_HOST                | 127.0.0.1          | used verbatim; startup refuses an exposed bind |
// | bind port                    | XMUSTARD_API_PORT                | 8042               | used verbatim; the bind fails       |
// | auth mode                    | XMUSTARD_AUTH                    | auto               | startup refuses (validateStartup)   |
// | TLS cert / key               | XMUSTARD_API_TLS_CERT/_KEY       | empty (no TLS)     | used verbatim; a half pair is no TLS|
// | insecure-bind override       | XMUSTARD_ALLOW_INSECURE_BIND     | off (only "1")     | anything else, including " 1", is off |
// | request body cap             | XMUSTARD_MAX_BODY_BYTES          | 32 MiB             | kept at the default                 |
// | in-flight body cap           | XMUSTARD_MAX_INFLIGHT_BODIES     | 12                 | kept at the default                 |
// | shutdown drain               | XMUSTARD_SHUTDOWN_DRAIN_SECONDS  | 15 s               | kept at the default                 |
// | hook answer budget           | XMUSTARD_HOOK_BUDGET_MS          | 180 ms             | kept at the default (20..5000 ms)   |
// | operator hook matchers       | XMUSTARD_HOOK_MATCHERS           | none               | compiled once; invalid stops startup |
// | upstream reference roots     | XMUSTARD_UPSTREAM_ROOTS          | empty              | non-absolute entries are dropped    |
// | MCP auto-registration        | XMUSTARD_MCP_AUTO_REGISTER       | on (only "0" off)  | anything but "0" is on              |
// | MCP standing memory          | XMUSTARD_MCP_STANDING_MEMORY     | on (only "0" off)  | anything but "0" is on              |
// | exposure posture             | XMUSTARD_PROFILE/PLATFORM/...    | core profile       | startup refuses (see loadExposurePosture) |
//
// The exposure posture (profile, read-only, disabled tools, workspace/host/origin
// allowlists, registration roots and limit, why_failed commands) is loaded by the
// same call and carried in the config, so the route-gate middleware, whomai, the
// registration policy and startup validation all see one snapshot.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"xmustard/api-go/internal/compaction"
	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/hooks"
	"xmustard/api-go/internal/workspaceops"
)

// The environment variable names the config reads. They are constants so
// config_test.go can assert the documented surface and nothing reads a name twice.
const (
	envDataDir           = "XMUSTARD_DATA_DIR"
	envAPIHost           = "XMUSTARD_API_HOST"
	envAPIPort           = "XMUSTARD_API_PORT"
	envAuth              = "XMUSTARD_AUTH"
	envTLSCert           = "XMUSTARD_API_TLS_CERT"
	envTLSKey            = "XMUSTARD_API_TLS_KEY"
	envAllowInsecureBind = "XMUSTARD_ALLOW_INSECURE_BIND"
	envMaxBodyBytes      = "XMUSTARD_MAX_BODY_BYTES"
	envMaxInFlightBodies = "XMUSTARD_MAX_INFLIGHT_BODIES"
	envShutdownDrain     = "XMUSTARD_SHUTDOWN_DRAIN_SECONDS"
	envHookBudgetMS      = "XMUSTARD_HOOK_BUDGET_MS"
	envUpstreamRoots     = "XMUSTARD_UPSTREAM_ROOTS"
	envMCPAutoRegister   = "XMUSTARD_MCP_AUTO_REGISTER"
	envMCPStandingMemory = "XMUSTARD_MCP_STANDING_MEMORY"
)

// The compiled defaults named in the table above.
const (
	dataDirDefault           = "../backend/data"
	apiHostDefault           = "127.0.0.1"
	apiPortDefault           = "8042"
	authModeDefault          = "auto"
	maxRequestBodyBytes      = 32 << 20 // 32 MiB
	maxInFlightBodiesDefault = 12
	shutdownDrainDefault     = 15 * time.Second
	hookBudgetDefault        = 180 * time.Millisecond
	hookBudgetMinMS          = 20
	hookBudgetMaxMS          = 5000
)

// config is every environment input the API reads, loaded once. Zero-value members
// are the documented defaults where that is meaningful; loadConfig fills every one.
type config struct {
	// dataDir is the runtime data root: the governance store, token store, workspace
	// registry, evidence spool and session ledger all live under it.
	dataDir string

	// bind and transport
	host, port        string
	authMode          string // auto | required | off
	authConfigured    bool   // at least one bearer credential exists (sampled at load)
	tlsCert, tlsKey   string
	allowInsecureBind bool

	// admission limits
	maxBodyBytes      int64
	maxInFlightBodies int
	shutdownDrain     time.Duration
	limits            bodyLimit       // fixed once, from the cap above; shared by the middleware and /api/health
	evidenceLimits    evidence.Limits // the evidence store's limits, from XMUSTARD_EVIDENCE_* at load

	// hook answer budget (XMUSTARD_HOOK_BUDGET_MS, 20..5000 ms)
	hookBudget time.Duration

	// upstream reference roots: absolute paths a capture may reference
	upstreamRoots []string

	// MCP session defaults for the HTTP endpoint (loaded records a real load, so a
	// zero-value literal falls back to the defaults rather than reading as "off")
	mcpAutoRegister   bool
	mcpStandingMemory bool
	loaded            bool

	// exposure posture: profile, read-only, tool/workspace/host/origin allowlists,
	// registration roots and limit, why_failed commands
	posture    exposurePosture
	postureErr error
	// matchers is XMUSTARD_HOOK_MATCHERS compiled once at load (WS-N16) and handed to
	// the hook routes, so the daemon parses the variable once at startup and never on the
	// event path; matchersErr refuses startup for a pattern that does not compile.
	matchers    *hooks.MatcherSet
	matchersErr error
	// compactionErr is the WS-N15 per-adapter compaction declaration check: every
	// adapter this build serves must declare a condenser or an explicit no-compaction
	// reason. Nothing at run time compacts yet (the HAR-09 gateway is not built), so this
	// is the registration-time refusal the row asks for, with no behaviour change.
	compactionErr error
}

// loadConfig reads every input once from the process environment.
func loadConfig() config { return loadConfigFrom(os.Getenv) }

// loadConfigFrom is loadConfig over an injected lookup, so the precedence rules can be
// tested without depending on the test process environment. It deliberately reads
// each variable exactly once: the single-shot assertion in config_test.go counts the
// lookups a load makes.
func loadConfigFrom(getenv func(string) string) config {
	// A data directory is used verbatim, as the old dataDir() returned it: only an
	// empty value is unset. A whitespace-only value is that path, not the default.
	dir := getenv(envDataDir)
	if dir == "" {
		dir = dataDirDefault
	}
	posture, postureErr := loadExposurePostureFrom(getenv)
	c := config{
		dataDir:           dir,
		host:              envValue(getenv, envAPIHost, apiHostDefault),
		port:              envValue(getenv, envAPIPort, apiPortDefault),
		authMode:          strings.ToLower(strings.TrimSpace(envValue(getenv, envAuth, authModeDefault))),
		authConfigured:    workspaceops.HasAuthConfigured(dir),
		tlsCert:           getenv(envTLSCert),
		tlsKey:            getenv(envTLSKey),
		allowInsecureBind: getenv(envAllowInsecureBind) == "1",
		maxBodyBytes:      positiveInt64(getenv(envMaxBodyBytes), maxRequestBodyBytes),
		maxInFlightBodies: positiveInt(getenv(envMaxInFlightBodies), maxInFlightBodiesDefault),
		shutdownDrain:     positiveSeconds(getenv(envShutdownDrain), shutdownDrainDefault),
		hookBudget:        hookBudgetFrom(getenv(envHookBudgetMS)),
		upstreamRoots:     absolutePaths(getenv(envUpstreamRoots)),
		mcpAutoRegister:   strings.TrimSpace(getenv(envMCPAutoRegister)) != "0",
		mcpStandingMemory: strings.TrimSpace(getenv(envMCPStandingMemory)) != "0",
		loaded:            true,
		posture:           posture,
		postureErr:        postureErr,
	}
	c.posture.Loopback = c.loopback()
	c.matchers, c.matchersErr = hooks.CompileMatcherSet(getenv(hooks.MatcherEnv))
	c.compactionErr = compaction.RequireAdapters(servedCompactionAdapters())
	// The evidence store's limits are loaded here, once, and reused when the store is
	// built, so the per-original cap part of the capture cap health advertises is the
	// one the store enforces.
	c.evidenceLimits = evidence.LimitsFromEnv()
	c.limits = newBodyLimit(c, c.evidenceLimits.MaxOriginal)
	return c
}

// normalized fills any zero member with its compiled default, so a config built by a
// fixture (a literal with only the fields it cares about) still carries working caps.
// loadConfig always returns a fully filled value; this only backs the fixture seam.
func (c config) normalized() config {
	if c.loaded {
		return c // a real load already filled every field; no second environment read
	}
	def := loadConfig()
	if c.dataDir == "" {
		c.dataDir = def.dataDir
	}
	if c.host == "" {
		c.host = def.host
	}
	if c.port == "" {
		c.port = def.port
	}
	if c.authMode == "" {
		c.authMode = def.authMode
	}
	if c.maxBodyBytes <= 0 {
		c.maxBodyBytes = def.maxBodyBytes
	}
	if c.maxInFlightBodies <= 0 {
		c.maxInFlightBodies = def.maxInFlightBodies
	}
	if c.shutdownDrain <= 0 {
		c.shutdownDrain = def.shutdownDrain
	}
	if c.hookBudget <= 0 {
		c.hookBudget = def.hookBudget
	}
	if c.evidenceLimits.MaxOriginal <= 0 {
		c.evidenceLimits = evidence.LimitsFromEnv()
	}
	// any zero admission field rebuilds the whole bodyLimit, so its fields never mix a
	// fixture value with a default one
	if c.limits.stream <= 0 || c.limits.reserved <= 0 || c.limits.slots == nil {
		c.limits = newBodyLimit(c, c.evidenceLimits.MaxOriginal)
	}
	// The two MCP defaults are true, so a zero-value literal cannot say whether it meant
	// "off" or "unset". A loaded config has already returned above; reaching here means
	// this is a fixture literal, so it takes the defaults.
	c.mcpAutoRegister = def.mcpAutoRegister
	c.mcpStandingMemory = def.mcpStandingMemory
	return c
}

// configForPosture is the loaded config with a fixture's posture, so a test-built
// handler stack and its route table share one data directory and one set of limits.
func configForPosture(p exposurePosture) config {
	c := loadConfig()
	c.posture, c.postureErr = p, nil
	c.posture.Loopback = c.loopback()
	return c
}

// loadServerConfig is loadConfig with an explicit data directory: the seam the CLI
// help and tests use. The server always goes through loadConfig, which takes the
// directory from the environment.
func loadServerConfig(dir string) serverConfig {
	c := loadConfig()
	c.dataDir = dir
	c.authConfigured = workspaceops.HasAuthConfigured(dir)
	return c
}

// serverConfig names the startup config in the older call sites; it is the same type.
type serverConfig = config

func (c config) addr() string   { return net.JoinHostPort(c.host, c.port) }
func (c config) hasTLS() bool   { return c.tlsCert != "" && c.tlsKey != "" }
func (c config) loopback() bool { return isLoopbackHost(c.host) }

// isLoopbackHost reports whether host names only the loopback interface. Anything
// else — including the unspecified 0.0.0.0/:: and unresolvable names — is treated as
// an exposed bind.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// validateStartup is the fail-closed startup interlock:
//   - XMUSTARD_AUTH must be auto, required or off;
//   - required without configured credentials is refused on every bind (it would
//     reject every caller, or tempt an operator to weaken it);
//   - a non-loopback bind requires XMUSTARD_AUTH=required AND configured credentials
//     (off is always fatal there, whatever tokens or overrides exist) AND transport
//     security (TLS, or the explicit insecure-bind override for a TLS-terminating proxy).
func validateStartup(c config) error {
	if c.postureErr != nil {
		return c.postureErr
	}
	// XMUSTARD_HOOK_MATCHERS holds only patterns that compile (WS-N16), so an invalid
	// matcher is a startup error rather than a route that has to match every call; the set
	// loadConfig compiled is the one the hook routes serve.
	if c.matchersErr != nil {
		return c.matchersErr
	}
	// Every adapter this build serves declares a compaction policy (WS-N15): a condenser
	// or an explicit no-compaction reason. Nothing compacts at run time yet, so the check
	// changes no behaviour; it refuses a build that adds an adapter with no declaration.
	if c.compactionErr != nil {
		return c.compactionErr
	}
	switch c.authMode {
	case "auto", "required", "off":
	default:
		return fmt.Errorf("invalid XMUSTARD_AUTH=%q; use auto, required or off", c.authMode)
	}
	if c.authMode == "required" && !c.authConfigured {
		return fmt.Errorf("XMUSTARD_AUTH=required but no credentials are configured; run `xmustard-api mint-token <id> admin` first")
	}
	if c.loopback() {
		return nil
	}
	if c.authMode != "required" {
		return fmt.Errorf("refusing non-loopback bind %s with XMUSTARD_AUTH=%s; set XMUSTARD_AUTH=required and mint credentials", c.host, c.authMode)
	}
	if !c.hasTLS() && !c.allowInsecureBind {
		return fmt.Errorf("refusing non-loopback bind without TLS; set XMUSTARD_API_TLS_CERT/KEY, or XMUSTARD_ALLOW_INSECURE_BIND=1 if TLS is terminated by a front proxy")
	}
	return nil
}

// --- the request-context carrier ---

// configCtxKey carries the loaded config to the middleware and handlers, the same way
// postureCtxKey carries the posture. It is the outermost value the handler stack sees.
const configCtxKey ctxKey = "config"

// withConfig installs the loaded config on every request the handler stack serves.
func withConfig(c config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), configCtxKey, &c)))
	})
}

// configOf is the loaded config a handler runs under. A handler stack built without
// buildHandler (a unit fixture that mounts the middleware directly) has no config in
// its context; it loads the process environment instead, which is what the fixture
// set up.
func configOf(r *http.Request) config {
	if c, ok := r.Context().Value(configCtxKey).(*config); ok && c != nil {
		return *c
	}
	return loadConfig()
}

// dataDirOf is the configured data root for a request: the value loaded once at
// startup, never a fresh environment lookup on the server path.
func dataDirOf(r *http.Request) string { return configOf(r).dataDir }

// --- small parse helpers: one rule per documented row ---

// envValue returns the value unchanged, or the compiled default only when it is
// unset (empty). It is the old envDefault rule: a value is used as given, never
// trimmed, so a whitespace-only setting is a value (and, for the bind host and port,
// one startup or the bind itself refuses), not the default.
func envValue(getenv func(string) string, name, def string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return def
}

// positiveInt64 keeps def unless the value is a positive integer.
func positiveInt64(raw string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && v > 0 {
		return v
	}
	return def
}

// positiveInt keeps def unless the value is a positive integer.
func positiveInt(raw string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		return v
	}
	return def
}

// positiveSeconds parses a positive whole number of seconds, else def.
func positiveSeconds(raw string, def time.Duration) time.Duration {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

// hookBudgetFrom parses XMUSTARD_HOOK_BUDGET_MS: 20 to 5,000 ms, else the default.
func hookBudgetFrom(raw string) time.Duration {
	if ms, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && ms >= hookBudgetMinMS && ms <= hookBudgetMaxMS {
		return time.Duration(ms) * time.Millisecond
	}
	return hookBudgetDefault
}

// absolutePaths splits an OS path list, keeping only absolute entries.
func absolutePaths(raw string) []string {
	var out []string
	for _, p := range filepath.SplitList(raw) {
		if filepath.IsAbs(p) {
			out = append(out, p)
		}
	}
	return out
}

// servedCompactionAdapters is every adapter this build carries a client's conversation
// for: the capture clients plus every hook client (WS-N15). The compaction package's
// shipped table declares a policy for each of them, and a test holds the two lists
// together, so this is a live registration check rather than a static one.
func servedCompactionAdapters() []string {
	names := evidence.ClientNames()
	for _, c := range hooks.Clients {
		names = append(names, c.Name, c.Format)
	}
	return names
}
