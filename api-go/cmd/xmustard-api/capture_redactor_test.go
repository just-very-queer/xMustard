package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/redact"
	"xmustard/api-go/internal/workspaceops"
)

// Test secrets are assembled at run time so the source holds no literal credential.
func captureSecrets(rng *rand.Rand) (text string, secrets, rules []string) {
	tok := func(alphabet string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	gh := "gh" + "p_" + tok(alnum, 36)
	aws := "AK" + "IA" + tok("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 16)
	bearer := tok(alnum, 40)
	pw := "hunter2-" + tok(alnum, 8)
	dbpw := "Tr0ub4dor-" + tok(alnum, 6)
	keyLines := []string{tok(alnum+"+/", 64), tok(alnum+"+/", 64), tok(alnum+"+/", 20) + "=="}
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----\n" + strings.Join(keyLines, "\n") + "\n-----END " + "RSA PRIVATE KEY-----"
	text = "clone with token " + gh + "\n" +
		"aws_access_key_id = " + aws + "\n" +
		"curl -H 'Authorization: Bearer " + bearer + "' https://api.example.test\n" +
		`{"user":"deploy","password":"` + pw + `"}` + "\n" +
		"DATABASE_URL=postgres://admin:" + dbpw + "@db:5432/app\n" +
		pem + "\n"
	return text, []string{gh, aws, bearer, pw, dbpw, keyLines[0], keyLines[1]},
		[]string{"github_token", "aws_access_key_id", "bearer_token", "secret_field", "url_credentials", "private_key"}
}

// The default build redacts every capture with the WS-05 rules (no test redactor is
// installed here): the reply, the retained original and search never show a secret,
// for a Claude hook body, a Pi tool_result and a raw body, with the secrets placed
// past the decoder's 32 KiB writes and the redactor's first 128 KiB window.
func TestCaptureRouteRedactsWithTheProductionRedactor(t *testing.T) {
	f := newEvidenceFixture(t, true)
	alice, _ := workspaceops.MintToken(f.dir, "alice", "agent")
	rng := rand.New(rand.NewSource(1))
	var lead strings.Builder
	for i := 0; lead.Len() < 150<<10; i++ {
		fmt.Fprintf(&lead, "ok line %05d padding-padding-padding-padding\n", i)
	}
	text, secrets, rules := captureSecrets(rng)
	output := lead.String() + text + "--- FAIL: TestLast (0.00s)\nFAIL\n"
	escaped, _ := json.Marshal(output)
	piBody := `{"type":"tool_result","toolName":"bash","toolCallId":"c1","input":{"command":"make test"},` +
		`"content":[{"type":"text","text":` + string(escaped) + `}],"isError":true}`
	cases := []struct{ name, query, body string }{
		{"claude hook", "format=claude&client=claude", claudeBashBody(output)},
		{"pi tool_result", "format=pi&client=pi", piBody},
		{"raw", "client=pi&tool=bash&command=make%20test&exit_code=2", output},
	}
	for _, tc := range cases {
		code, b, _ := f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence/capture?"+tc.query, alice, strings.NewReader(tc.body), nil)
		if code != 200 {
			t.Fatalf("%s: %d %s", tc.name, code, b[:min(len(b), 300)])
		}
		var res evidence.Delivery
		_ = json.Unmarshal(b, &res)
		orig, _ := f.expandAll(t, res.Handle, alice)
		for _, s := range secrets {
			if bytes.Contains(b, []byte(s)) || bytes.Contains(orig, []byte(s)) {
				t.Fatalf("%s: a secret survived (reply %v, original %v)", tc.name, bytes.Contains(b, []byte(s)), bytes.Contains(orig, []byte(s)))
			}
		}
		for _, rule := range rules {
			if !bytes.Contains(orig, []byte("[REDACTED:"+rule+"]")) {
				t.Fatalf("%s: no %s marker in the retained original", tc.name, rule)
			}
		}
		if !bytes.Contains(orig, []byte("ok line 03000 padding")) || !bytes.Contains(orig, []byte("--- FAIL: TestLast")) {
			t.Fatalf("%s: the redactor changed text that holds no secret", tc.name)
		}
		code, b, _ = f.do(t, "GET", "/api/workspaces/"+f.ws+"/evidence/search?handle="+res.Handle+"&query=ghp_", alice, nil, nil)
		var sr evidence.SearchResult
		_ = json.Unmarshal(b, &sr)
		if code != 200 || sr.Matches != 0 {
			t.Fatalf("%s: the secret is searchable: %d %s", tc.name, code, b)
		}
	}
}

// panicRedactor stands for a redactor with a bug.
type panicRedactor struct{ io.Writer }

func (panicRedactor) Write([]byte) (int, error) { panic("detector bug") }
func (panicRedactor) Flush() error              { return nil }

// retainedOriginals counts the originals kept for the fixture's workspace.
func retainedOriginals(f *evidenceFixture) int {
	n := 0
	entries, _ := filepath.Glob(filepath.Join(f.dir, "evidence", f.ws, "*"))
	for _, e := range entries {
		if fi, err := os.Stat(filepath.Join(e, "raw.bin")); err == nil && fi.Size() > 0 {
			n++
		}
	}
	return n
}

// secretBytes returns a GitHub-token-shaped value and a secret field, both assembled at
// run time so the source holds no literal credential.
func secretBytes(rng *rand.Rand) (token, field, rule string) {
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 36)
	for i := range b {
		b[i] = alnum[rng.Intn(len(alnum))]
	}
	token = "gh" + "p_" + string(b)
	field = "hunter2-" + string(b[:8])
	return token, `{"user":"deploy","password":"` + field + `"}`, "github_token"
}

// The two retention paths that do not go through the capture route also redact: a
// delivered tool result (the MCP delivery middleware's spoolWriter) and a result posted
// to POST .../evidence. Each stores a secret-shaped value only as its marker, in the
// reply and in the paged original.
func TestDeliveryAndPostedResultsAreRedacted(t *testing.T) {
	f := newEvidenceFixture(t, true)
	rng := rand.New(rand.NewSource(2))
	token, field, rule := secretBytes(rng)
	// The fixture's `search` prints f.big; replace it with one oversized JSON result that
	// carries both secrets in known hit fields (name, reason), so both paths reduce and
	// retain a handle past the 64 KiB default target.
	var sb strings.Builder
	sb.WriteString(`{"query":"x","hits":[`)
	for i := 0; i < 3000; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"kind":"symbol","name":"%s","path":"src/f%04d.go","line":%d,"score":1,"reason":%q}`, token, i, i+1, field)
	}
	sb.WriteString(`]}`)
	bigFile := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(bigFile, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", writeScript(t, `case "$1" in
search) cat `+bigFile+` ;;
*) echo '{}' ;;
esac
`))

	// delivery path: a delivered call's oversized result is spooled by spoolWriter
	code, b, h := f.do(t, "GET", "/api/workspaces/"+f.ws+"/search?q=x", "", nil, deliver)
	if code != 200 || h.Get(deliveryHeader) != evidence.DeliveryVersion {
		t.Fatalf("delivered search: %d %s", code, b[:min(len(b), 300)])
	}
	var d evidence.Delivery
	_ = json.Unmarshal(b, &d)
	if d.Handle == "" {
		t.Fatalf("the oversized delivered result must issue a handle: %+v", d)
	}
	orig, _ := f.expandAll(t, d.Handle, "")
	for _, s := range []string{token, field} {
		if bytes.Contains(b, []byte(s)) || bytes.Contains(orig, []byte(s)) {
			t.Fatalf("delivery retained a secret (reply %v, original %v)", bytes.Contains(b, []byte(s)), bytes.Contains(orig, []byte(s)))
		}
	}
	if !bytes.Contains(orig, []byte("[REDACTED:"+rule+"]")) {
		t.Fatalf("delivery original lacks the %s marker: %s", rule, orig[:min(len(orig), 400)])
	}

	// posted path: POST .../evidence with an oversized body reduces and retains
	body := []byte(sb.String())
	code, b, _ = f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence?tool=search&client=pi&content_type=text/plain", "", bytes.NewReader(body), nil)
	if code != 200 {
		t.Fatalf("posted evidence: %d %s", code, b[:min(len(b), 300)])
	}
	var pd evidence.Delivery
	_ = json.Unmarshal(b, &pd)
	if pd.Handle == "" {
		t.Fatalf("the oversized posted result must issue a handle: %+v", pd)
	}
	pOrig, _ := f.expandAll(t, pd.Handle, "")
	for _, s := range []string{token, field} {
		if bytes.Contains(b, []byte(s)) || bytes.Contains(pOrig, []byte(s)) {
			t.Fatalf("POST /evidence retained a secret (reply %v, original %v)", bytes.Contains(b, []byte(s)), bytes.Contains(pOrig, []byte(s)))
		}
	}
	if !bytes.Contains(pOrig, []byte("[REDACTED:"+rule+"]")) {
		t.Fatalf("posted original lacks the %s marker", rule)
	}
}

// A server without a redactor refuses both non-capture retention paths, exactly as the
// capture route does, rather than retaining unredacted bytes.
func TestDeliveryAndPostRefuseWithoutRedactor(t *testing.T) {
	prev := captureRedactor
	captureRedactor = nil
	t.Cleanup(func() { captureRedactor = prev })
	f := newEvidenceFixture(t, true)
	code, b, _ := f.do(t, "GET", "/api/workspaces/"+f.ws+"/search?q=x", "", nil, deliver)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(b), `"redaction_unavailable"`) {
		t.Fatalf("delivery without a redactor: %d %s", code, b[:min(len(b), 300)])
	}
	code, b, _ = f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence?tool=search", "", bytes.NewReader(f.big), nil)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(b), `"redaction_unavailable"`) {
		t.Fatalf("POST /evidence without a redactor: %d %s", code, b[:min(len(b), 300)])
	}
	if n := retainedOriginals(f); n != 0 {
		t.Fatalf("%d originals retained without a redactor", n)
	}
}

// A redactor that fails refuses the posted result (503 redaction_failed), and the
// delivered call it was refused through is not a 200 envelope either; nothing is
// retained on either path.
func TestDeliveryAndPostRefuseWhenTheRedactorFails(t *testing.T) {
	withCaptureRedactor(t, func(w io.Writer) evidence.StreamRedactor { return panicRedactor{w} })
	f := newEvidenceFixture(t, true)
	code, b, h := f.do(t, "GET", "/api/workspaces/"+f.ws+"/search?q=x", "", nil, deliver)
	if code == http.StatusOK || h.Get(deliveryHeader) != "" || strings.Contains(string(b), `"projection"`) {
		t.Fatalf("a delivered call whose redactor failed must not deliver: %d %s", code, b[:min(len(b), 300)])
	}
	code, b, _ = f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence?tool=search", "", bytes.NewReader(f.big), nil)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(b), `"redaction_failed"`) {
		t.Fatalf("POST /evidence with a failing redactor: %d %s", code, b[:min(len(b), 300)])
	}
	if n := retainedOriginals(f); n != 0 {
		t.Fatalf("%d originals retained after a redactor failure", n)
	}
}

// A redactor that fails refuses the capture (503 redaction_failed), answers instead
// of dropping the connection, and retains nothing.
func TestCaptureRouteRefusesWhenTheRedactorFails(t *testing.T) {
	withCaptureRedactor(t, func(w io.Writer) evidence.StreamRedactor { return panicRedactor{w} })
	f := newEvidenceFixture(t, true)
	alice, _ := workspaceops.MintToken(f.dir, "alice", "agent")
	for _, q := range []string{"format=claude&client=claude", "client=pi&tool=bash"} {
		body := claudeBashBody(goTestLog(4000))
		if !strings.HasPrefix(q, "format=") {
			body = goTestLog(4000)
		}
		code, b, _ := f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence/capture?"+q, alice, strings.NewReader(body), nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(string(b), `"redaction_failed"`) {
			t.Fatalf("%s: %d %s", q, code, b)
		}
	}
	if n := retainedOriginals(f); n != 0 {
		t.Fatalf("%d originals retained after a redactor failure", n)
	}
}

// The output of a secret path (WS-72 denylist) is refused with 422 secret_path and
// never retained, wherever the body names the path, and whichever path the reducer
// would select: a harmless caller path does not hide a secret one in the body, nor
// the tool input's path one in the response. Templates stay capturable.
func TestCaptureRouteRefusesSecretPaths(t *testing.T) {
	f := newEvidenceFixture(t, true)
	alice, _ := workspaceops.MintToken(f.dir, "alice", "agent")
	content, _ := json.Marshal(strings.Repeat("API_URL=https://internal.example.test\nFEATURE=on\n", 1000))
	// read is a Claude Read body naming inputPath in its tool input and responsePath
	// in its response
	read := func(inputPath, responsePath string, inputFirst bool) string {
		input := `"tool_input":{"file_path":"` + inputPath + `"}`
		response := `"tool_response":{"type":"text","file":{"filePath":"` + responsePath + `","content":` + string(content) + `}}`
		if !inputFirst {
			input, response = response, input
		}
		return `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"Read",` + input + `,` + response + `,"tool_use_id":"t1"}`
	}
	const env, readme = "/home/dev/app/.env", "/home/dev/app/README.md"
	refused := []struct{ query, body string }{
		{"format=claude&client=claude", read(env, env, true)},
		{"format=claude&client=claude", read("/home/dev/app/.env.production", "/home/dev/app/.env.production", false)},
		{"format=claude&client=claude", read("/home/dev/.ssh/config", "/home/dev/.ssh/config", true)},
		{"client=pi&tool=read&path=deploy/.npmrc&target=1024", string(content)},
		{"format=claude&client=claude&path=README.md", read(env, env, true)},
		{"format=claude&client=claude", read(readme, env, true)},
		{"format=claude&client=claude&path=deploy/.npmrc", read(readme, readme, false)},
	}
	for _, tc := range refused {
		code, b, _ := f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence/capture?"+tc.query, alice, strings.NewReader(tc.body), nil)
		if code != http.StatusUnprocessableEntity || !strings.Contains(string(b), `"secret_path"`) {
			t.Fatalf("%s: %d %s", tc.query, code, b[:min(len(b), 300)])
		}
	}
	if n := retainedOriginals(f); n != 0 {
		t.Fatalf("%d originals of secret paths retained", n)
	}
	for _, body := range []string{read("/home/dev/app/.env.example", "/home/dev/app/.env.example", true), read(readme, readme, true)} {
		code, b, _ := f.do(t, "POST", "/api/workspaces/"+f.ws+"/evidence/capture?format=claude&client=claude", alice, strings.NewReader(body), nil)
		if code != 200 {
			t.Fatalf("%.80s: %d %s", body, code, b[:min(len(b), 300)])
		}
	}
}

// The production redactor fits the capture window with room for the decoder: 16 MiB
// of nothing but secrets, in the decoder's 32 KiB writes, grows the live heap by
// less than a quarter of captureWindowBytes. The units are the densest secrets each kind
// of rule finds, each replaced by a longer marker; the literal value of a secret
// environment variable (8 bytes, the shortest one kept) is redacted by a redactor
// built as workspaceops.OutputRedactor builds it, from an environment that holds it.
func TestCaptureRedactorFitsTheCaptureWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 16 MiB per unit")
	}
	withEnv := func(w io.Writer) evidence.StreamRedactor {
		return redact.New(redact.WithEnv(redact.SecretEnv([]string{"DB_PASSWORD=hunter22"})...)).NewWriter(w)
	}
	units := []struct {
		redactor func(io.Writer) evidence.StreamRedactor
		unit     string
	}{
		{captureRedactor, "password=Zx9!Zx9!\n"}, {captureRedactor, "secret=x\n"}, {captureRedactor, `"secret":"x"`},
		{withEnv, "hunter22"}, {withEnv, "hunter22\n"},
	}
	for _, u := range units {
		chunk := bytes.Repeat([]byte(u.unit), (32<<10)/len(u.unit))
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		base, peak := ms.HeapAlloc, uint64(0)
		var out countingWriter
		red := &failClosed{next: u.redactor(&out)}
		for written := 0; written < 16<<20; written += len(chunk) {
			if _, err := red.Write(chunk); err != nil {
				t.Fatal(err)
			}
			if written%(1<<20) < len(chunk) {
				runtime.GC()
				runtime.ReadMemStats(&ms)
				peak = max(peak, ms.HeapAlloc)
			}
		}
		if err := red.Flush(); err != nil {
			t.Fatal(err)
		}
		runtime.KeepAlive(red)
		growth := int64(peak) - int64(base)
		t.Logf("%-14.14q x16 MiB: %d MiB out, live heap growth peak %d KiB (capture window %d KiB)", u.unit, out.n>>20, growth>>10, captureWindowBytes>>10)
		if out.n <= 16<<20 {
			t.Fatalf("%q: %d bytes out for 16 MiB in; every unit is a secret, and its marker is longer", u.unit, out.n)
		}
		if growth >= captureWindowBytes/4 {
			t.Fatalf("%q: the capture redactor holds %d KiB, beyond a quarter of the %d KiB capture window", u.unit, growth>>10, captureWindowBytes>>10)
		}
	}
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}
