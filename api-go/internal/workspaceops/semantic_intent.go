package workspaceops

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// The opt-in semantic intent lane's Go-owned surface (WS-N34, OQ-N34 default off).
//
// Rust owns the index, the bounded candidate funnel, the RRF lane and the recorded
// fixture provider. Go owns the switch, the operator-only credential and fixture
// selection, the egress notice, and the decision of whether an intent search may carry
// a provider at all. Default is off: no switch, no acknowledged notice, no fixture, or
// no key means the deterministic hits are returned unchanged with an explicit
// `semantic_unavailable` degradation and zero network calls. Nothing here reads or
// writes repository-controlled content: the switch, the fixture path and the key are
// environment-only, and a fixture inside the workspace is refused (a repository file
// narrows; it never widens what may leave the machine).

const (
	// SemanticEnabledEnv is the operator-only switch (docs/CONFIG.md, WS-CFG reserve).
	// Presence of a key or a fixture never opts in.
	SemanticEnabledEnv = "XMUSTARD_ENGINE_SEMANTIC_ENABLED"
	// SemanticProviderEnv selects the typed-decision provider. `fixture` (the default
	// when a fixture path is set) reads a recorded response file; `typesafe` names the
	// direct deployment whose transport this build does not ship, so it always holds
	// the lane rather than making a call.
	SemanticProviderEnv = "XMUSTARD_ENGINE_INTENT_PROVIDER"
	// SemanticFixtureEnv is the recorded-fixture path: an absolute path outside the
	// workspace, bounded and validated here before the core is asked to rank with it.
	SemanticFixtureEnv = "XMUSTARD_ENGINE_INTENT_FIXTURE"
	// SemanticQuestionIDEnv names the fixture entry the query is classified against.
	// The question text is the query itself.
	SemanticQuestionIDEnv = "XMUSTARD_ENGINE_INTENT_QUESTION_ID"
	// SemanticProviderKeyEnv is the direct deployment's credential. It is read from the
	// process environment only, never logged, and never sent anywhere by this build.
	SemanticProviderKeyEnv = "TYPESAFE_API_KEY"

	// SemanticNoticeVersion is the egress notice this build requires. A recorded
	// acknowledgement of another version is not an acknowledgement: the lane is held
	// until the notice is accepted again.
	SemanticNoticeVersion = "n34-1"
	// SemanticNotice is the non-bypassable egress notice, printed by
	// `xmustard-ops semantic enable` and quoted in docs/SECURITY.md.
	SemanticNotice = "Enabling the semantic intent lane sends the query and selected, bounded repository excerpts to the configured provider. xMustard does not control provider retention. Do not enable it for repositories or content you are not authorized to send."

	// maxSemanticFixtureBytes bounds the fixture read before it is parsed.
	maxSemanticFixtureBytes = 4 << 20
	// maxSemanticQuestionIDLen bounds the fixture entry name.
	maxSemanticQuestionIDLen = 64
)

// semanticNoticeFile is where an acknowledgement records its notice version and time
// (private, under the operator data directory).
func semanticNoticeFile(dataDir string) string {
	return filepath.Join(dataDir, "semantic-notice.json")
}

// SemanticNoticeRecord is one recorded acknowledgement.
type SemanticNoticeRecord struct {
	Version        string `json:"version"`
	AcknowledgedAt string `json:"acknowledged_at"`
}

// RecordSemanticNotice records that the current notice version was accepted. The file
// is written atomically with 0600 permissions; it holds no secret and no repository
// content.
func RecordSemanticNotice(dataDir string) (*SemanticNoticeRecord, error) {
	record := SemanticNoticeRecord{Version: SemanticNoticeVersion, AcknowledgedAt: nowUTC()}
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dataDir, ".semantic-notice-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpName, semanticNoticeFile(dataDir)); err != nil {
		return nil, err
	}
	return &record, nil
}

// ReadSemanticNotice returns the recorded acknowledgement, or nil when none exists or
// the record is unreadable. An unreadable record is not an acknowledgement.
func ReadSemanticNotice(dataDir string) *SemanticNoticeRecord {
	raw, err := os.ReadFile(semanticNoticeFile(dataDir))
	if err != nil || len(raw) > maxSemanticFixtureBytes {
		return nil
	}
	var record SemanticNoticeRecord
	if json.Unmarshal(raw, &record) != nil {
		return nil
	}
	return &record
}

// ClearSemanticNotice removes the acknowledgement (semantic disable).
func ClearSemanticNotice(dataDir string) error {
	err := os.Remove(semanticNoticeFile(dataDir))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SemanticState is the operator-facing state of the switch and its preconditions.
type SemanticState struct {
	Enabled      bool   `json:"enabled"`
	Notice       string `json:"notice_version"`
	Acknowledged bool   `json:"notice_acknowledged"`
	Provider     string `json:"provider,omitempty"`
	Fixture      string `json:"fixture,omitempty"`
	QuestionID   string `json:"question_id,omitempty"`
	// Held names why an enabled switch is not in force ("notice", "fixture", …). Empty
	// when the lane would run.
	Held string `json:"held,omitempty"`
}

// SemanticStatus reports the current state without changing anything.
func SemanticStatus(dataDir string) SemanticState {
	state := SemanticState{Notice: SemanticNoticeVersion}
	getenv := os.Getenv
	state.Enabled = envSwitchOn(getenv(SemanticEnabledEnv))
	record := ReadSemanticNotice(dataDir)
	state.Acknowledged = record != nil && record.Version == SemanticNoticeVersion
	state.Provider = strings.TrimSpace(getenv(SemanticProviderEnv))
	state.Fixture = strings.TrimSpace(getenv(SemanticFixtureEnv))
	state.QuestionID = strings.TrimSpace(getenv(SemanticQuestionIDEnv))
	plan := resolveSemanticIntentPlan("", state.Acknowledged, getenv)
	state.Held = plan.Held
	return state
}

// IntentPlan says whether one intent search may carry a provider.
type IntentPlan struct {
	Enabled     bool
	FixturePath string
	QuestionID  string
	// Held is the precondition that held the lane ("" when enabled). It explains the
	// degradation in tests and `semantic status`; the wire carries the closed
	// `semantic_unavailable` name.
	Held string
	// Token binds a paging cursor to the semantic settings that produced the ranking.
	Token string
}

// resolveSemanticIntentPlan decides the lane for one request. `root` is the workspace the
// search resolves; it may be empty when only the switch state is being reported (semantic
// status), in which case the fixture's location inside the workspace cannot be checked and
// the plan is reported as if it lies outside it. Every holding reason is one of the closed
// names below; only an enabled plan carries a path and a question.
func resolveSemanticIntentPlan(root string, acknowledged bool, getenv func(string) string) IntentPlan {
	plan := IntentPlan{}
	raw := strings.TrimSpace(getenv(SemanticEnabledEnv))
	if raw == "" || !envSwitchOn(raw) {
		plan.Held = "disabled"
		return plan
	}
	if !acknowledged {
		plan.Held = "notice"
		return plan
	}
	question := strings.TrimSpace(getenv(SemanticQuestionIDEnv))
	if question == "" {
		question = "intent"
	}
	if len(question) > maxSemanticQuestionIDLen || strings.ContainsAny(question, "\x00\r\n") {
		plan.Held = "question"
		return plan
	}
	plan.QuestionID = question
	provider := strings.ToLower(strings.TrimSpace(getenv(SemanticProviderEnv)))
	if provider == "" {
		provider = "fixture"
	}
	switch provider {
	case "fixture":
	case "typesafe":
		// The direct deployment's credential is the missing-key fallback this row
		// tests. Even with it present, this build ships no transport: the lane is held
		// and no call is made.
		if strings.TrimSpace(getenv(SemanticProviderKeyEnv)) == "" {
			plan.Held = "key_missing"
			return plan
		}
		plan.Held = "provider_unimplemented"
		return plan
	default:
		plan.Held = "provider_unknown"
		return plan
	}
	fixture := strings.TrimSpace(getenv(SemanticFixtureEnv))
	if fixture == "" || !filepath.IsAbs(fixture) {
		plan.Held = "fixture"
		return plan
	}
	fixture = filepath.Clean(fixture)
	rawFixture, err := readBoundedFile(fixture, maxSemanticFixtureBytes)
	if err != nil || !validFixtureRecording(rawFixture, question) {
		plan.Held = "fixture_invalid"
		return plan
	}
	// The token binds a page to the fixture and question a ranking was produced under.
	// It deliberately does not depend on the workspace root, so the budget layer (which
	// signs a cursor before the route resolves the root) and the route agree on it.
	sum := sha256.Sum256(rawFixture)
	plan.Token = "intent:" + question + ":" + hex.EncodeToString(sum[:8])
	if root != "" && pathWithinRoot(root, fixture) {
		// A repository file narrows; it never selects what is sent to a provider.
		plan.Held = "fixture_in_repo"
		return plan
	}
	plan.FixturePath = fixture
	plan.Enabled = true
	return plan
}

// SemanticRankingToken is the paging-binding part of a semantic plan, computed from the
// same environment and notice a search resolves, so the budget layer's cursor and the
// route's page agree on one ranking key. The fixture's location inside the workspace is
// not part of the token (it depends on the session's root and cannot change a fixture's
// bytes); it is empty for any mode but intent and for a lane held before a fixture is
// read.
func SemanticRankingToken(dataDir, mode string) string {
	if mode != SearchModeIntent {
		return ""
	}
	acknowledged := false
	if record := ReadSemanticNotice(dataDir); record != nil {
		acknowledged = record.Version == SemanticNoticeVersion
	}
	return resolveSemanticIntentPlan("", acknowledged, os.Getenv).Token
}

// envSwitchOn reads the switch's truthy spellings; anything unrecognized is off (egress
// is opt-in, so an ambiguous value never opts in).
func envSwitchOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// pathWithinRoot reports whether path is the root or lies beneath it, comparing
// symlink-resolved forms when they resolve so a symlinked fixture cannot hide inside
// the workspace.
func pathWithinRoot(root, path string) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return true // cannot prove it is outside: refuse
	}
	if resolved, rerr := filepath.EvalSymlinks(rootAbs); rerr == nil {
		rootAbs = resolved
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	if resolved, rerr := filepath.EvalSymlinks(pathAbs); rerr == nil {
		pathAbs = resolved
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	if err != nil {
		return true
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

// readBoundedFile reads at most limit bytes and refuses anything longer.
func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("fixture is larger than %d bytes", limit)
	}
	return raw, nil
}

// validFixtureRecording checks the shape the core's FixtureProvider reads: a map from
// question id to candidate id to probability in [0,1], with this request's question
// present. Validating here means a bad recording holds the lane instead of making the
// core exit and the whole search fail: every error path preserves deterministic hits.
func validFixtureRecording(raw []byte, question string) bool {
	var recording map[string]map[string]float64
	if json.Unmarshal(raw, &recording) != nil {
		return false
	}
	answers, ok := recording[question]
	if !ok {
		return false
	}
	for _, probability := range answers {
		if math.IsNaN(probability) || math.IsInf(probability, 0) || probability < 0 || probability > 1 {
			return false
		}
	}
	return true
}

// withIntentDegradation adds the lane's closed degradation name to a result that
// requested intent without an enabled provider, unless the core already reported a
// semantic degradation. A result that cannot be decoded is returned unchanged.
func withIntentDegradation(raw json.RawMessage) json.RawMessage {
	var page map[string]json.RawMessage
	if json.Unmarshal(raw, &page) != nil {
		return raw
	}
	var degradations []string
	if page["degradations"] != nil {
		if json.Unmarshal(page["degradations"], &degradations) != nil {
			return raw
		}
	}
	for _, degradation := range degradations {
		if strings.HasPrefix(degradation, "semantic_") {
			return raw
		}
	}
	degradations = append(degradations, "semantic_unavailable")
	encoded, err := json.Marshal(degradations)
	if err != nil {
		return raw
	}
	page["degradations"] = encoded
	out, err := json.Marshal(page)
	if err != nil {
		return raw
	}
	return out
}
