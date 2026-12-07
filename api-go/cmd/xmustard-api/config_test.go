package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xmustard/api-go/internal/evidence"
)

// countingEnv is a lookup that counts how many times each variable is read and
// answers from a fixed map: the load-once guarantee is measured, not assumed.
type countingEnv struct {
	values map[string]string
	reads  map[string]int
	total  int
}

func newCountingEnv(values map[string]string) *countingEnv {
	return &countingEnv{values: values, reads: map[string]int{}}
}

func (e *countingEnv) get(name string) string {
	e.reads[name]++
	e.total++
	return e.values[name]
}

// TestConfigLoadsEveryInputExactlyOnce is the WS-48 acceptance for the keys the
// loader owns: a single load reads each of them at most once. The environment map
// names every key the loader knows plus one unused key, so a double read would show
// up as a second lookup of that name.
//
// Two groups are outside the count, because they are read through their owning
// package rather than the injected lookup: the evidence store's limits
// (XMUSTARD_EVIDENCE_*, read by evidence.LimitsFromEnv) and whether credentials
// exist (XMUSTARD_AUTH_TOKENS, read by workspaceops.HasAuthConfigured). Those are
// process-environment reads that happen once per load, not per request; the
// route-level check in TestRequestPathReadsNoneOfTheConfigEnvironment is what pins
// the request path for them.
func TestConfigLoadsEveryInputExactlyOnce(t *testing.T) {
	clearProfileEnv(t)
	values := map[string]string{
		envDataDir:           t.TempDir(),
		envAPIHost:           "127.0.0.1",
		envAPIPort:           "8042",
		envAuth:              "auto",
		envTLSCert:           "/tmp/cert.pem",
		envTLSKey:            "/tmp/key.pem",
		envAllowInsecureBind: "1",
		envMaxBodyBytes:      "8388608",
		envMaxInFlightBodies: "6",
		envShutdownDrain:     "9",
		envHookBudgetMS:      "120",
		envUpstreamRoots:     t.TempDir(),
		envMCPAutoRegister:   "0",
		envMCPStandingMemory: "0",
		"XMUSTARD_UNUSED":    "x", // never read by the loader
	}
	env := newCountingEnv(values)
	c := loadConfigFrom(env.get)

	for name, n := range env.reads {
		if n > 1 {
			t.Errorf("%s read %d times in one load; want at most one", name, n)
		}
	}
	if env.reads["XMUSTARD_UNUSED"] != 0 {
		t.Errorf("an unrelated variable was read during load")
	}
	// A second load would double every count, so a once-only assertion here also proves
	// the counts are per load and not cumulative state.
	firstTotal := env.total
	_ = loadConfigFrom(env.get)
	if env.total != 2*firstTotal {
		t.Fatalf("a second load read %d variables, want another %d", env.total-firstTotal, firstTotal)
	}
	if c.dataDir != values[envDataDir] || c.host != "127.0.0.1" || c.port != "8042" ||
		c.authMode != "auto" || c.tlsCert != "/tmp/cert.pem" || c.tlsKey != "/tmp/key.pem" ||
		!c.allowInsecureBind || c.maxBodyBytes != 8388608 || c.maxInFlightBodies != 6 ||
		c.shutdownDrain != 9*time.Second || c.hookBudget != 120*time.Millisecond ||
		len(c.upstreamRoots) != 1 || c.mcpAutoRegister || c.mcpStandingMemory {
		t.Fatalf("loaded config does not carry the environment: %+v", c)
	}
}

// TestRequestPathReadsNoneOfTheConfigEnvironment proves the running server serves
// requests from the config it was built with and not from the environment: the
// config is loaded, then every key it owns is changed in the environment, and the
// responses still carry the loaded values. A health or body-cap handler that went
// back to reading os.Getenv per request (as the pre-WS-48 code did for
// XMUSTARD_AUTH and XMUSTARD_MAX_BODY_BYTES), or a middleware built without the
// snapshot, would fail here.
func TestRequestPathReadsNoneOfTheConfigEnvironment(t *testing.T) {
	t.Setenv("XMUSTARD_AUTH_TOKENS", "")
	loadDir := t.TempDir()
	t.Setenv(envDataDir, loadDir)
	t.Setenv(envAuth, "auto")
	t.Setenv(envMaxBodyBytes, "1048576") // a small built cap, so the 413 is cheap to reach
	c := loadConfig()
	// Change every input the loader owns after the load.
	t.Setenv(envDataDir, t.TempDir())
	t.Setenv(envAuth, "off")
	t.Setenv(envMaxBodyBytes, "67108864")
	t.Setenv(envMaxInFlightBodies, "99")
	t.Setenv(envAPIHost, "0.0.0.0")
	t.Setenv(envAPIPort, "1")
	t.Setenv(envHookBudgetMS, "4000")
	t.Setenv(envShutdownDrain, "1")
	t.Setenv(envMCPAutoRegister, "0")
	t.Setenv(envMCPStandingMemory, "0")
	t.Setenv(envUpstreamRoots, t.TempDir())
	t.Setenv(envAllowInsecureBind, "1")

	srv := httptest.NewServer(buildHandler(c, newAPIHandlerWithConfig(c)))
	defer srv.Close()

	// The health view is the loaded snapshot: its auth block, its data directory
	// fingerprint and its request body cap are c's, not the changed environment's.
	resp, err := http.Get(srv.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatalf("health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health through the config-carrying stack: %d", resp.StatusCode)
	}
	if got := h["data_dir_id"]; got != dataDirID(loadDir) {
		t.Fatalf("health data_dir_id %v is not the loaded directory's %s", got, dataDirID(loadDir))
	}
	auth, _ := h["auth"].(map[string]any)
	if auth["mode"] != "auto" {
		t.Fatalf("health auth mode %v is not the loaded auto", auth["mode"])
	}
	budgetBlock, _ := h["budget"].(map[string]any)
	if got, _ := budgetBlock["request_body_cap_bytes"].(float64); int64(got) != c.limits.ordinary {
		t.Fatalf("request_body_cap_bytes %v is not the loaded %d", budgetBlock["request_body_cap_bytes"], c.limits.ordinary)
	}

	// The body-limit middleware is the loaded one too: a body just over the built cap
	// answers 413 even though the environment now allows a much larger one. The
	// handler never runs for a body refused at the middleware.
	big := strings.Repeat("x", int(c.maxBodyBytes)+1)
	resp, err = http.Post(srv.URL+"/api/health", "application/json", strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a body past the built cap answered %d, not 413 (the middleware read the environment)", resp.StatusCode)
	}
	// and a body under the built cap is served, so the 413 is the cap and not a
	// blanket refusal
	resp, err = http.Post(srv.URL+"/api/health", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a small body answered %d", resp.StatusCode)
	}
}

// TestDataDirPrecedence pins the documented default: unset means ../backend/data, and
// the environment wins when set. The data directory is the only path-like key, so its
// row in config.go's table is the one asserted end to end.
func TestDataDirPrecedence(t *testing.T) {
	if got := loadConfigFrom(func(string) string { return "" }).dataDir; got != dataDirDefault {
		t.Fatalf("default data dir: want %q, got %q", dataDirDefault, got)
	}
	want := t.TempDir()
	if got := loadConfigFrom(func(n string) string {
		if n == envDataDir {
			return want
		}
		return ""
	}).dataDir; got != want {
		t.Fatalf("XMUSTARD_DATA_DIR: want %q, got %q", want, got)
	}
	// a path is used verbatim: a whitespace-only value is a path, not the default
	padded := " ../backend/data "
	if got := loadConfigFrom(func(n string) string {
		if n == envDataDir {
			return padded
		}
		return ""
	}).dataDir; got != padded {
		t.Fatalf("a padded data dir must be used verbatim: want %q, got %q", padded, got)
	}
}

// TestBindHostAndPortAreUsedVerbatim pins the other two verbatim rows: the old
// envDefault left the value as given, so a padded host or port is that value (and
// startup or the bind refuses it), never a trimmed one.
func TestBindHostAndPortAreUsedVerbatim(t *testing.T) {
	c := loadConfigFrom(func(n string) string {
		switch n {
		case envAPIHost:
			return " 127.0.0.1 "
		case envAPIPort:
			return " 8042 "
		}
		return ""
	})
	if c.host != " 127.0.0.1 " || c.port != " 8042 " {
		t.Fatalf("host/port must be used verbatim: %q %q", c.host, c.port)
	}
	// an unset host and port take the defaults
	d := loadConfigFrom(func(string) string { return "" })
	if d.host != apiHostDefault || d.port != apiPortDefault {
		t.Fatalf("defaults: %q %q", d.host, d.port)
	}
}

// TestConfigDefaultsAndMalformedValues pins the per-key rule from config.go's table: a
// malformed value keeps the compiled default (the pre-existing "ignore and default"
// behaviour for these variables is preserved), and an absent one is the default.
func TestConfigDefaultsAndMalformedValues(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want func(config) bool
		desc string
	}{
		{"body cap default", nil, func(c config) bool { return c.maxBodyBytes == maxRequestBodyBytes }, "32 MiB"},
		{"body cap malformed", map[string]string{envMaxBodyBytes: "-5"}, func(c config) bool { return c.maxBodyBytes == maxRequestBodyBytes }, "default kept"},
		{"body cap zero", map[string]string{envMaxBodyBytes: "0"}, func(c config) bool { return c.maxBodyBytes == maxRequestBodyBytes }, "default kept"},
		{"in-flight default", nil, func(c config) bool { return c.maxInFlightBodies == maxInFlightBodiesDefault }, "12"},
		{"in-flight malformed", map[string]string{envMaxInFlightBodies: "lots"}, func(c config) bool { return c.maxInFlightBodies == maxInFlightBodiesDefault }, "default kept"},
		{"drain default", nil, func(c config) bool { return c.shutdownDrain == shutdownDrainDefault }, "15s"},
		{"drain malformed", map[string]string{envShutdownDrain: "soon"}, func(c config) bool { return c.shutdownDrain == shutdownDrainDefault }, "default kept"},
		{"hook budget default", nil, func(c config) bool { return c.hookBudget == hookBudgetDefault }, "180ms"},
		{"hook budget below floor", map[string]string{envHookBudgetMS: "5"}, func(c config) bool { return c.hookBudget == hookBudgetDefault }, "default kept"},
		{"hook budget above ceiling", map[string]string{envHookBudgetMS: "6000"}, func(c config) bool { return c.hookBudget == hookBudgetDefault }, "default kept"},
		{"hook budget in range", map[string]string{envHookBudgetMS: "2000"}, func(c config) bool { return c.hookBudget == 2*time.Second }, "applied"},
		{"insecure bind off", nil, func(c config) bool { return !c.allowInsecureBind }, "off"},
		{"insecure bind non-1", map[string]string{envAllowInsecureBind: "yes"}, func(c config) bool { return !c.allowInsecureBind }, "only 1 turns it on"},
		// " 1" is not the literal value: the override compares exactly, so a padded
		// value stays off (it does not widen the security override)
		{"insecure bind padded", map[string]string{envAllowInsecureBind: " 1"}, func(c config) bool { return !c.allowInsecureBind }, `only the exact "1" turns it on`},
		{"mcp defaults on", nil, func(c config) bool { return c.mcpAutoRegister && c.mcpStandingMemory }, "on"},
		{"mcp zero turns off", map[string]string{envMCPAutoRegister: "0", envMCPStandingMemory: "0"}, func(c config) bool { return !c.mcpAutoRegister && !c.mcpStandingMemory }, "off"},
		{"mcp non-zero stays on", map[string]string{envMCPAutoRegister: "1", envMCPStandingMemory: "true"}, func(c config) bool { return c.mcpAutoRegister && c.mcpStandingMemory }, "on"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range tc.env {
				env[k] = v
			}
			if !tc.want(loadConfigFrom(func(n string) string { return env[n] })) {
				t.Fatalf("%s: %s", tc.name, tc.desc)
			}
		})
	}
}

// TestUpstreamRootsKeepOnlyAbsoluteEntries pins the documented rule for the reference
// roots: a relative entry is dropped, so a captured reference can never resolve relative
// to the daemon's cwd.
func TestUpstreamRootsKeepOnlyAbsoluteEntries(t *testing.T) {
	abs := t.TempDir()
	env := map[string]string{envUpstreamRoots: abs + string(filepath.ListSeparator) + "relative/dir"}
	c := loadConfigFrom(func(n string) string { return env[n] })
	if len(c.upstreamRoots) != 1 || c.upstreamRoots[0] != abs {
		t.Fatalf("upstream roots: want [%s], got %v", abs, c.upstreamRoots)
	}
}

// TestConfigCarriesOnePostureSnapshot pins that the posture is loaded with the rest of
// the config, once, and that a conflicting profile setting is surfaced by validateStartup
// rather than read again per request.
func TestConfigCarriesOnePostureSnapshot(t *testing.T) {
	clearProfileEnv(t)
	t.Setenv("XMUSTARD_PROFILE", "platform")
	c := loadConfig()
	if c.postureErr != nil || c.posture.profile() != profilePlatform {
		t.Fatalf("posture: %+v err %v", c.posture, c.postureErr)
	}
	if err := validateStartup(c); err != nil {
		t.Fatalf("a loopback platform bind with auto auth must validate: %v", err)
	}

	clearProfileEnv(t)
	t.Setenv("XMUSTARD_PROFILE", "core")
	t.Setenv("XMUSTARD_PLATFORM", "1")
	bad := loadConfig()
	if bad.postureErr == nil {
		t.Fatal("conflicting profile settings must be a config error")
	}
	if err := validateStartup(bad); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("startup must refuse the conflict, got %v", err)
	}
}

// TestNormalizedFillsFixtureDefaults pins the fixture seam: a config literal with only
// the fields a test cares about still carries working admission limits, so the health
// block reports the same caps the middleware enforces.
func TestNormalizedFillsFixtureDefaults(t *testing.T) {
	c := config{dataDir: t.TempDir(), authMode: "auto"}.normalized()
	if c.host == "" || c.port == "" || c.maxBodyBytes <= 0 || c.maxInFlightBodies <= 0 ||
		c.shutdownDrain <= 0 || c.hookBudget <= 0 || c.limits.stream <= 0 {
		t.Fatalf("normalized config left a field empty: %+v", c)
	}
	if c.limits.capture > c.limits.stream {
		t.Fatalf("capture cap %d exceeds the stream cap %d", c.limits.capture, c.limits.stream)
	}
	// the store's per-original limit binds the capture cap by default
	if c.limits.capture != min(c.maxBodyBytes, evidence.DefaultMaxOriginal) {
		t.Fatalf("capture cap: got %d", c.limits.capture)
	}
}

// TestConfigSnapshotIsWhatHandlersRead proves a handler reads the config installed on
// its request, not the environment: a config whose data directory differs from
// XMUSTARD_DATA_DIR is the one dataDirOf sees.
func TestConfigSnapshotIsWhatHandlersRead(t *testing.T) {
	fromEnv := t.TempDir()
	installed := t.TempDir()
	t.Setenv(envDataDir, fromEnv)
	var seen string
	h := withConfig(loadConfigFrom(func(n string) string {
		if n == envDataDir {
			return installed
		}
		return ""
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = dataDirOf(r) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	if seen != installed {
		t.Fatalf("handler saw %q; want the installed snapshot %q", seen, installed)
	}
}

// TestConfigOfFallsBackForAnUnwrappedRequest guards the fixture seam: a request that
// never passed buildHandler/the route table still gets a usable config, loaded from the
// environment (the server itself always installs its own snapshot).
func TestConfigOfFallsBackForAnUnwrappedRequest(t *testing.T) {
	req := httptest.NewRequest("GET", "/x", nil)
	c := configOf(req)
	if c.dataDir == "" || c.maxBodyBytes <= 0 {
		t.Fatalf("a bare request must still see a usable config: %+v", c)
	}
}
