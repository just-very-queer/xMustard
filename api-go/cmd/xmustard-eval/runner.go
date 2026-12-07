package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"xmustard/api-go/internal/runverdict"
)

// Run status values. Only "completed" runs enter the paired statistics; the others
// are named in the report with their reason.
const (
	StatusCompleted   = "completed"
	StatusSkipped     = "skipped"
	StatusError       = "error" // harness failure; not the agent's outcome
	StatusInterrupted = "interrupted"
	// StatusClientError marks a run whose client failed (non-zero exit or an error
	// event, not a timeout) when the run config pre-registers exclude_client_errors.
	StatusClientError = "client_error"
)

// RunSchema versions each runs.jsonl record.
const RunSchema = "xmustard.eval.run/v1"

// ClientConfig locates one client binary.
type ClientConfig struct {
	Bin          string   `yaml:"bin" json:"bin,omitempty"`
	Args         []string `yaml:"args" json:"args,omitempty"`
	Extension    string   `yaml:"extension" json:"extension,omitempty"` // pi: the xMustard Pi adapter entry
	MaxBudgetUSD float64  `yaml:"max_budget_usd" json:"max_budget_usd,omitempty"`
}

// ThresholdConfig is the pre-registered go/no-go bar handed to memory_harness.go's
// CompareArms. Numeric parity thresholds are defined in WS-50; these defaults only
// keep the verdict computable.
type ThresholdConfig struct {
	MaxP           float64 `yaml:"max_p" json:"max_p"`
	MinSolvedDelta float64 `yaml:"min_solved_delta" json:"min_solved_delta"`
	BootstrapIters int     `yaml:"bootstrap_iters" json:"bootstrap_iters"`
	Alpha          float64 `yaml:"alpha" json:"alpha"`
}

// RunConfig is one executor invocation (run-config YAML plus flags).
type RunConfig struct {
	Driver        string                  `yaml:"driver" json:"driver"`
	Model         string                  `yaml:"model" json:"model"`
	Arms          []string                `yaml:"arms" json:"arms"`
	ReferenceArm  string                  `yaml:"reference_arm" json:"reference_arm"`
	Repeats       int                     `yaml:"repeats" json:"repeats"`
	Seed          int64                   `yaml:"seed" json:"seed"`
	Containment   string                  `yaml:"containment" json:"containment"`
	Clients       map[string]ClientConfig `yaml:"clients" json:"clients,omitempty"`
	Stack         StackConfig             `yaml:"stack" json:"stack"`
	Hooks         map[string][]string     `yaml:"hooks" json:"hooks,omitempty"`
	Peers         []PeerConfig            `yaml:"peers" json:"peers,omitempty"`
	Pricing       map[string]Price        `yaml:"pricing" json:"pricing,omitempty"`
	Thresholds    ThresholdConfig         `yaml:"thresholds" json:"thresholds"`
	Tasks         []string                `yaml:"tasks" json:"tasks,omitempty"`
	FakeFailArms  []string                `yaml:"fake_fail_arms" json:"fake_fail_arms,omitempty"`
	KeepWorktrees bool                    `yaml:"keep_worktrees" json:"keep_worktrees,omitempty"`
	// ExcludeClientErrors pre-registers that runs whose client failed (non-zero exit
	// or an error final event; timeouts are outcomes) leave the paired statistics as
	// client_error instead of counting as unsolved.
	ExcludeClientErrors bool `yaml:"exclude_client_errors" json:"exclude_client_errors,omitempty"`

	Fake bool `yaml:"-" json:"fake"`

	// resolved by prepare
	arms     []Arm
	self     string
	outDir   string
	workRoot string
	contain  string
	hidden   []string // paths the agent may neither read nor write
	// hiddenRepos are the git directories and other-worktree copies through which the
	// hidden files would still be readable (see repoPaths)
	hiddenRepos []string
	xmNames     []string // process names attributed to the xMustard tree
	// dry-run knobs (never read from YAML)
	fakeProbe     []string
	fakeSleepMS   int
	fakeExit      int
	fakeDetach    bool
	fakeGitConfig string
}

func (c *RunConfig) peer(name string) (PeerConfig, bool) {
	for _, p := range c.Peers {
		if p.Name == name {
			return p, true
		}
	}
	return PeerConfig{}, false
}

func (c *RunConfig) client() ClientConfig { return c.Clients[c.Driver] }

// prepare validates the configuration and fills defaults. Every problem found is
// reported, in a fixed order, not only the first.
func (c *RunConfig) prepare(corpus *Corpus, outDir string) error {
	errs := c.prepareDriver()
	errs = append(errs, c.prepareArms()...)
	// WS-N31: a new result must name its dataset version, so `run` refuses here, before
	// doing any work, and not only when Execute starts. `report` reads a legacy
	// eval.json through writeReport, which never calls prepare, so old results stay
	// readable.
	if !corpus.Dataset.Versioned() {
		errs = append(errs, errors.New("refusing to run: corpus "+corpus.Path+" names no dataset version (WS-N31); state dataset.name, dataset.version and dataset.commit"))
	}
	c.fillDefaults(corpus)
	errs = append(errs, c.checkPeers()...)
	errs = append(errs, c.checkTaskFilter(corpus)...)
	self, err := os.Executable()
	if err != nil {
		errs = append(errs, err)
	}
	c.self = self
	errs = append(errs, c.prepareStack()...)
	errs = append(errs, c.preparePiAdapter()...)
	abs, err := filepath.Abs(outDir)
	if err != nil {
		errs = append(errs, err)
	}
	c.outDir = abs
	errs = append(errs, c.prepareHidden(corpus)...)
	c.xmNames = attributedNames(c.Stack)
	mode, err := resolveContainment(c.Containment)
	if err != nil {
		errs = append(errs, err)
	}
	c.contain = mode
	return errors.Join(errs...)
}

// prepareDriver resolves fake:<driver> and requires a known driver, and a fixed model
// for a real-model run.
func (c *RunConfig) prepareDriver() []error {
	var errs []error
	if kind, ok := strings.CutPrefix(c.Driver, "fake:"); ok {
		c.Fake, c.Driver = true, kind
	}
	if !slices.Contains(driverNames, c.Driver) {
		errs = append(errs, fmt.Errorf("driver must be one of %v (or fake:<driver> for a dry run)", driverNames))
	}
	if !c.Fake && strings.TrimSpace(c.Model) == "" {
		errs = append(errs, errors.New("a fixed --model is required for real-model runs"))
	}
	return errs
}

// prepareArms parses the arms (DefaultArms when none are named) and picks the
// reference arm when none is named: the baseline when it runs, else the first arm.
func (c *RunConfig) prepareArms() []error {
	var errs []error
	if len(c.Arms) == 0 {
		c.Arms = slices.Clone(DefaultArms)
	}
	c.arms = nil
	for _, a := range c.Arms {
		arm, err := parseArm(a)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c.arms = append(c.arms, arm)
	}
	if c.ReferenceArm == "" {
		c.ReferenceArm = ArmBaseline
		if !slices.Contains(c.Arms, ArmBaseline) && len(c.Arms) > 0 {
			c.ReferenceArm = c.Arms[0]
		}
	}
	if !slices.Contains(c.Arms, c.ReferenceArm) {
		errs = append(errs, fmt.Errorf("reference_arm %q is not among the arms", c.ReferenceArm))
	}
	return errs
}

// fillDefaults sets the pre-registered defaults of what was left unset.
func (c *RunConfig) fillDefaults(corpus *Corpus) {
	if c.Repeats <= 0 {
		c.Repeats = max(corpus.Defaults.Repeats, 1)
	}
	c.Seed = cmp.Or(c.Seed, 20260925)
	c.Thresholds.MaxP = cmp.Or(c.Thresholds.MaxP, 0.05)
	c.Thresholds.BootstrapIters = cmp.Or(c.Thresholds.BootstrapIters, 10000)
	c.Thresholds.Alpha = cmp.Or(c.Thresholds.Alpha, 0.05)
}

// checkPeers checks every peer and records its owner-decision rule.
func (c *RunConfig) checkPeers() []error {
	var errs []error
	for i := range c.Peers {
		rule, err := c.Peers[i].check()
		if err != nil {
			errs = append(errs, err)
		}
		c.Peers[i].OwnerDecisionRule = rule
	}
	return errs
}

// checkTaskFilter requires every filtered task to exist in the corpus.
func (c *RunConfig) checkTaskFilter(corpus *Corpus) []error {
	var errs []error
	for _, id := range c.Tasks {
		if !slices.ContainsFunc(corpus.Tasks, func(t Task) bool { return t.ID == id }) {
			errs = append(errs, fmt.Errorf("task filter names unknown task %q", id))
		}
	}
	return errs
}

// prepareStack defaults the stack kind (real when its binaries are named, stub for a
// dry run, else none) and checks what that kind needs: the real stack's three
// binaries exist (absolute paths), and the stub only backs fake-driver runs.
func (c *RunConfig) prepareStack() []error {
	if c.Stack.Kind == "" {
		switch {
		case c.Stack.APIBin != "" || c.Stack.MCPBin != "":
			c.Stack.Kind = StackReal
		case c.Fake:
			c.Stack.Kind = StackStub
		default:
			c.Stack.Kind = StackNone
		}
	}
	var errs []error
	switch c.Stack.Kind {
	case StackReal:
		if c.Stack.CoreBin == "" {
			c.Stack.CoreBin = os.Getenv("XMUSTARD_CORE_BIN")
		}
		for name, p := range map[string]*string{"api_bin": &c.Stack.APIBin, "mcp_bin": &c.Stack.MCPBin, "core_bin": &c.Stack.CoreBin} {
			if *p == "" {
				errs = append(errs, fmt.Errorf("stack.%s is required for the real stack", name))
				continue
			}
			abs, err := filepath.Abs(*p)
			if err == nil {
				_, err = os.Stat(abs)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("stack.%s: %v", name, err))
			}
			*p = abs
		}
	case StackStub:
		if !c.Fake {
			errs = append(errs, errors.New("the stub stack is for fake-driver dry runs only"))
		}
	case StackNone:
	default:
		errs = append(errs, fmt.Errorf("stack.kind must be real, stub or none"))
	}
	return errs
}

// preparePiAdapter wires the Pi adapter: the fake agent emulates it itself (the flag
// only marks the wiring), and a real Pi run of an xMustard arm requires it.
func (c *RunConfig) preparePiAdapter() []error {
	if c.Driver != "pi" || c.client().Extension != "" {
		return nil
	}
	if c.Fake {
		if c.Clients == nil {
			c.Clients = map[string]ClientConfig{}
		}
		cc := c.client()
		cc.Extension = "fake-xmustard-pi-adapter"
		c.Clients["pi"] = cc
		return nil
	}
	if c.Stack.Kind != StackNone {
		return []error{errors.New("clients.pi.extension (integrations/pi/src/index.ts) is required for xMustard arms under pi")}
	}
	return nil
}

// prepareHidden fixes the paths the sandboxed agent cannot read (the corpus's hidden
// files, the repositories they live in, the output directory) and refuses anything
// the agent or the contained API must execute or load that lives in one of them.
func (c *RunConfig) prepareHidden(corpus *Corpus) []error {
	corpusHidden := corpus.hiddenPaths()
	c.hiddenRepos = repoPaths(corpusHidden)
	c.hidden = append(append(corpusHidden, c.hiddenRepos...), c.outDir)
	mustRead := []string{c.Stack.MCPBin, c.client().Extension, c.client().Bin}
	if c.Stack.Kind == StackReal {
		mustRead = append(mustRead, c.Stack.APIBin, c.Stack.CoreBin)
	}
	if c.Fake || c.Stack.Kind == StackStub {
		mustRead = append(mustRead, c.self) // the fake agent and the stub MCP bridge
	}
	var errs []error
	for _, p := range mustRead {
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		for _, h := range c.hidden {
			if p == h || isWithin(p, h) {
				errs = append(errs, fmt.Errorf("%s is inside %s, which the agent cannot read", p, h))
			}
		}
	}
	return errs
}

// attributedNames are the process names counted toward the xMustard tree: the fixed
// names plus the configured real-stack binaries.
func attributedNames(stack StackConfig) []string {
	names := slices.Clone(xmustardProcNames)
	if stack.Kind == StackReal {
		for _, p := range []string{stack.APIBin, stack.MCPBin, stack.CoreBin} {
			names = append(names, filepath.Base(p))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Isolation records what the harness enforced for one run.
type Isolation struct {
	WorktreeDetached bool   `json:"worktree_detached"`
	OracleLeakScan   string `json:"oracle_leak_scan"` // clean | leaked | skipped
	OracleStagedPost bool   `json:"oracle_staged_after_agent"`
	// OracleJudgedCopy: the oracle ran in a copy of the agent's final snapshot, in a
	// directory every run's agent, setup and verify profile hides, reached through a
	// link at the worktree's own path.
	OracleJudgedCopy bool   `json:"oracle_judged_copy,omitempty"`
	Containment      string `json:"containment"`
	WorktreeRemoved  bool   `json:"worktree_removed"`
	// EscapedKilled counts processes of the run that outlived their process group
	// (found in the sampled tree of a command the run started, by the run marker, or
	// by a working directory in the run directory or the judge area) and were killed
	// before the tree was judged or after the oracle.
	EscapedKilled int `json:"escaped_processes_killed,omitempty"`
	// VerifyChangedTree is set when the visible verify step changed non-ignored files.
	// The oracle still judges the agent's final snapshot: the judge copy is reset to it.
	VerifyChangedTree bool   `json:"verify_changed_tree,omitempty"`
	KeptAt            string `json:"kept_at,omitempty"` // --keep-worktrees
}

// RunRecord is one line of runs.jsonl.
type RunRecord struct {
	Schema    string `json:"schema"`
	TaskID    string `json:"task_id"`
	TaskClass string `json:"task_class"`
	Arm       string `json:"arm"`
	Rep       int    `json:"rep"`
	Driver    string `json:"driver"`
	Fake      bool   `json:"fake,omitempty"`
	Model     string `json:"model,omitempty"`
	RepoSHA   string `json:"repo_sha,omitempty"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	// VerdictV2 is the canonical pipeline-run verdict (WS-N26), published beside the
	// legacy status. Absent on a record written before the field existed; the report
	// derives it then. It never changes status, exit_code or a denominator.
	VerdictV2 *runverdict.V2 `json:"verdict_v2,omitempty"`
	// UnreadableInputs names the corpus input a run is built from that could not be
	// read when its scratch repository was prepared: a fixture directory that could not
	// be copied or a pinned source repository that could not be fetched
	// (ErrUnreadableInput from prepareRepo). One of them makes the run incomplete.
	// Failures later in a run — staging an oracle, reading a reference patch, the leak
	// scan — end it as a harness error, not an unreadable input. Empty on a run whose
	// inputs were all readable.
	UnreadableInputs []string `json:"unreadable_inputs,omitempty"`
	// outDir is where the run's artifacts and logs live; it is not published.
	outDir       string         `json:"-"`
	Resolved     bool           `json:"resolved"`
	PromptSHA256 string         `json:"prompt_sha256,omitempty"`
	Client       *ClientExit    `json:"client,omitempty"`
	Transcript   *Transcript    `json:"transcript,omitempty"`
	ClientError  string         `json:"client_error,omitempty"` // non-zero exit or error event (not a timeout)
	Setup        []CheckResult  `json:"setup,omitempty"`
	Verify       *CheckResult   `json:"verify,omitempty"`
	Oracle       *CheckResult   `json:"oracle,omitempty"`
	Churn        *DiffChurn     `json:"churn,omitempty"`
	Localization *Localization  `json:"localization,omitempty"`
	RSS          *RSSSummary    `json:"rss,omitempty"`
	Stack        *StackInfo     `json:"stack,omitempty"`
	Memory       *MemoryMetrics `json:"memory,omitempty"`
	Gold         *GoldResult    `json:"gold,omitempty"`        // engine-lane code gold
	MemoryGold   *GoldResult    `json:"memory_gold,omitempty"` // memory-lane gold, a separate headline
	Isolation    *Isolation     `json:"isolation,omitempty"`
	Artifacts    string         `json:"artifacts,omitempty"`
	StartedAt    string         `json:"started_at,omitempty"`
	FinishedAt   string         `json:"finished_at,omitempty"`
}

// Manifest (eval.json) binds a result set to what produced it.
type Manifest struct {
	Schema         string            `json:"schema"`
	StartedAt      string            `json:"started_at"`
	FinishedAt     string            `json:"finished_at,omitempty"`
	Interrupted    bool              `json:"interrupted,omitempty"`
	Aborted        string            `json:"aborted,omitempty"` // why the executor stopped scheduling runs
	Corpus         string            `json:"corpus"`
	CorpusName     string            `json:"corpus_name"`
	CorpusSHA256   string            `json:"corpus_sha256"`
	CorpusSchema   string            `json:"corpus_schema"`
	CorpusFiles    map[string]string `json:"corpus_files_sha256"` // oracle sources and reference patches as loaded
	HiddenRepos    []string          `json:"hidden_repository_paths,omitempty"`
	Config         RunConfig         `json:"config"`
	Containment    string            `json:"containment"`
	ClientVersion  string            `json:"client_version"`
	CodexServers   []string          `json:"codex_user_mcp_servers,omitempty"`
	StackBinaries  map[string]string `json:"stack_binaries_sha256,omitempty"`
	Host           map[string]any    `json:"host"`
	DryRun         bool              `json:"dry_run"`
	ExecutorBinary string            `json:"executor_sha256,omitempty"`
	// ExecutorMaxRSS is the executor's own peak RSS, a separate line: it is not part
	// of the measured xMustard tree.
	ExecutorMaxRSS int64 `json:"executor_max_rss_bytes,omitempty"`
	// WS-N31 benchmark provenance. LegacyManifest marks an eval.json written before the
	// dataset block existed: its result is readable, and is reported unversioned/unknown
	// and excluded from direct comparison. BenchmarkCodeVersion is the executor
	// revision; Dataset is the corpus's provenance block as loaded.
	LegacyManifest       bool              `json:"legacy_manifest,omitempty"`
	BenchmarkCodeVersion string            `json:"benchmark_code_version"`
	Dataset              DatasetProvenance `json:"dataset"`
}

const manifestSchema = "xmustard.eval.manifest/v1"

// executor carries the per-invocation state runOne needs.
type executor struct {
	cfg         *RunConfig
	corpus      *Corpus
	driver      Driver
	registry    *worktreeRegistry
	userServers []string
	runsFile    *os.File
	aborted     string // set when the corpus changed on disk: no further runs start
}

// Execute runs every selected task under every arm, writes runs.jsonl, eval.json and
// the report into cfg.outDir, and returns ctx's error when interrupted.
func Execute(ctx context.Context, cfg *RunConfig, corpus *Corpus) (*Report, error) {
	// WS-N31: a new result must name its dataset. Refuse first, before the output
	// directory is created or a temp work root is made, so a refused run leaves nothing
	// behind; a legacy result (an eval.json from before this field) stays readable
	// through `report`, which never calls Execute.
	if !corpus.Dataset.Versioned() {
		q := corpus.Dataset.normalized()
		return nil, fmt.Errorf("refusing to record an unversioned result: corpus %s names no dataset version (dataset name %q, version %q, commit %q); "+
			"state dataset.name, dataset.version and dataset.commit (WS-N31); a result without a dataset version is refused",
			corpus.Path, q.Name, q.Version, q.Commit)
	}
	if err := os.MkdirAll(cfg.outDir, 0o755); err != nil {
		return nil, err
	}
	runsPath := filepath.Join(cfg.outDir, "runs.jsonl")
	if _, err := os.Stat(runsPath); err == nil {
		return nil, fmt.Errorf("%s already exists; use a fresh --out directory", runsPath)
	}
	d, err := driverByName(cfg.Driver)
	if err != nil {
		return nil, err
	}
	workRoot, err := os.MkdirTemp("", "xmustard-eval-")
	if err != nil {
		return nil, err
	}
	// The sweeps and the profiles use paths under the work root as they are, and both
	// match real paths (on macOS the temporary directory is under /var, a link).
	if real, err := filepath.EvalSymlinks(workRoot); err == nil {
		workRoot = real
	}
	cfg.workRoot = workRoot
	ex := &executor{cfg: cfg, corpus: corpus, driver: d, registry: newWorktreeRegistry()}
	if err := makeRunAreas(workRoot); err != nil {
		_ = os.RemoveAll(workRoot)
		return nil, err
	}
	removeOnCrash := workRoot
	if cfg.KeepWorktrees {
		removeOnCrash = filepath.Join(workRoot, "judge") // the staged oracles go regardless
	}
	wd, err := startWatchdog(cfg.self, filepath.Join(workRoot, "harness", "watchdog.state"), removeOnCrash)
	if err != nil {
		_ = os.RemoveAll(workRoot)
		return nil, fmt.Errorf("start watchdog: %w", err)
	}
	defer func() {
		// kept worktrees were forgotten by the registry; this removes only worktrees
		// a run did not reach its own cleanup for
		_ = ex.registry.removeAll()
		if !cfg.KeepWorktrees {
			_ = os.RemoveAll(workRoot)
		}
		wd.stop()
	}()

	m := &Manifest{Schema: manifestSchema, StartedAt: nowUTC(), Corpus: corpus.Path, CorpusName: corpus.Name,
		CorpusSHA256: corpus.SHA256, CorpusSchema: corpus.Schema, CorpusFiles: corpus.FileSHA256, HiddenRepos: cfg.hiddenRepos,
		Config: *cfg, Containment: cfg.contain, DryRun: cfg.Fake || cfg.Stack.Kind == StackStub,
		Host: map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "go": runtime.Version()}}
	m.BenchmarkCodeVersion = benchmarkCodeVersion
	m.Dataset = corpus.Dataset.normalized()
	m.Config.Peers = nil
	for _, p := range cfg.Peers {
		p.Env = nil // may hold credentials
		m.Config.Peers = append(m.Config.Peers, p)
	}
	m.ExecutorBinary, _ = fileSHA256(cfg.self)
	if cfg.Fake {
		m.ClientVersion = "fake:" + cfg.Driver
	} else {
		m.ClientVersion = clientVersion(binOr(cfg.client(), defaultBin(cfg.Driver)))
		if cfg.Driver == "codex" {
			if ex.userServers, err = codexUserServers(binOr(cfg.client(), "codex")); err != nil {
				return nil, err
			}
			m.CodexServers = ex.userServers
		}
	}
	if cfg.Stack.Kind == StackReal {
		m.StackBinaries = map[string]string{}
		for name, p := range map[string]string{"xmustard-api": cfg.Stack.APIBin, "xmustard-mcp": cfg.Stack.MCPBin, "xmustard-core": cfg.Stack.CoreBin} {
			m.StackBinaries[name], _ = fileSHA256(p)
		}
	}
	if err := writeJSONFile(filepath.Join(cfg.outDir, "eval.json"), m); err != nil {
		return nil, err
	}

	ex.runsFile, err = os.Create(runsPath)
	if err != nil {
		return nil, err
	}
	defer ex.runsFile.Close()

	type source struct {
		repo, sha string
		err       error
	}
	repos := map[string]source{}
	var tasks []*Task
	for i := range corpus.Tasks {
		t := &corpus.Tasks[i]
		if len(cfg.Tasks) > 0 && !slices.Contains(cfg.Tasks, t.ID) {
			continue
		}
		tasks = append(tasks, t)
		repo, sha, err := prepareRepo(corpus, t, filepath.Join(workRoot, "repos"))
		p := source{repo: repo, sha: sha}
		if err != nil {
			p.err = err
		}
		repos[t.ID] = p
	}

	stopping := func() bool { return ctx.Err() != nil || ex.aborted != "" }
	for rep := 0; rep < cfg.Repeats && !stopping(); rep++ {
		for _, t := range tasks {
			if stopping() {
				break
			}
			for _, arm := range armOrder(cfg.arms, cfg.Seed, t.ID, rep) {
				if stopping() {
					break
				}
				p := repos[t.ID]
				var rec RunRecord
				if p.err != nil {
					rec = ex.baseRecord(t, arm, rep, p.sha)
					rec.Status, rec.Reason = StatusError, "prepare repository: "+p.err.Error()
					if errors.Is(p.err, ErrUnreadableInput) {
						// The corpus input the run needed could not be read: an
						// unreadable input, so the verdict is incomplete, not failed.
						rec.UnreadableInputs = append(rec.UnreadableInputs, p.err.Error())
					}
				} else {
					rec = ex.runOne(ctx, t, arm, rep, p.repo, p.sha)
				}
				v := classifyRecord(&rec)
				rec.VerdictV2 = &v
				if err := ex.appendRecord(rec); err != nil {
					return nil, err
				}
			}
		}
	}
	if ex.aborted == "" {
		if err := corpus.checkIntegrity(); err != nil {
			ex.aborted = "corpus_changed: " + err.Error()
		}
	}
	m.FinishedAt = nowUTC()
	m.Interrupted = ctx.Err() != nil
	m.Aborted = ex.aborted
	m.ExecutorMaxRSS = selfMaxRSSBytes()
	if err := writeJSONFile(filepath.Join(cfg.outDir, "eval.json"), m); err != nil {
		return nil, err
	}
	rep, err := writeReport(cfg.outDir)
	if err != nil {
		return nil, err
	}
	if m.Interrupted {
		return rep, ctx.Err()
	}
	if m.Aborted != "" {
		return rep, errors.New("aborted: " + m.Aborted)
	}
	return rep, nil
}

// armOrder shuffles the arms per task and repetition with a seeded generator, so no
// arm systematically runs first (warm caches) while the order stays reproducible.
func armOrder(arms []Arm, seed int64, taskID string, rep int) []Arm {
	h := fnv.New64a()
	_, _ = io.WriteString(h, taskID+"#"+strconv.Itoa(rep))
	rng := rand.New(rand.NewSource(seed ^ int64(h.Sum64())))
	out := slices.Clone(arms)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func (ex *executor) appendRecord(rec RunRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := ex.runsFile.Write(append(b, '\n')); err != nil {
		return err
	}
	return ex.runsFile.Sync()
}

func (ex *executor) baseRecord(t *Task, arm Arm, rep int, sha string) RunRecord {
	return RunRecord{Schema: RunSchema, TaskID: t.ID, TaskClass: t.Class, Arm: arm.Name, Rep: rep,
		Driver: ex.cfg.Driver, Fake: ex.cfg.Fake, Model: ex.cfg.Model, RepoSHA: sha, outDir: ex.cfg.outDir}
}

func armDir(name string) string { return strings.ReplaceAll(name, ":", "-") }

func opaqueRunID(task, arm string, rep int) string {
	h := sha256.Sum256([]byte(task + "\x00" + arm + "\x00" + strconv.Itoa(rep)))
	return hex.EncodeToString(h[:6])
}

// repoDirName is the worktree's directory name: the fixture's or repository's own.
func repoDirName(c *Corpus, t *Task) string {
	src := t.Repo.Fixture
	if src == "" {
		src = t.Repo.Path
	}
	if name := filepath.Base(c.resolve(src)); name != "." && name != string(filepath.Separator) {
		return name
	}
	return "repo"
}

// Areas of the work root. harness and judge hold the harness's git directories,
// watchdog state and the oracle's judge copies; the others hold one entry per run,
// named by its run id.
var (
	harnessAreas = []string{"harness", "judge"}
	runAreas     = []string{"wt", "runrepos", "fake", "clientcfg"}
)

// makeRunAreas creates every area up front, so each profile hides an area as a whole,
// including entries of runs that start after the profile was made.
func makeRunAreas(workRoot string) error {
	for _, a := range harnessAreas {
		if err := os.MkdirAll(filepath.Join(workRoot, a), 0o700); err != nil {
			return err
		}
	}
	for _, a := range runAreas {
		if err := os.MkdirAll(filepath.Join(workRoot, a), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// areaSandbox hides the configured hidden paths and every work-root area, and allows
// back only the given directories. The scratch repositories and the operator's global
// git config are read-only.
func (ex *executor) areaSandbox(allow ...string) *sandbox {
	cfg := ex.cfg
	hidden := slices.Clone(cfg.hidden)
	for _, a := range append(slices.Clone(harnessAreas), runAreas...) {
		hidden = append(hidden, filepath.Join(cfg.workRoot, a))
	}
	readOnly := append([]string{filepath.Join(cfg.workRoot, "repos")}, gitConfigPaths()...)
	return &sandbox{mode: cfg.contain, hidden: hidden, readOnly: readOnly, allow: allow}
}

// sandboxFor is the containment for one run's agent, setup, verify and xMustard API:
// the run's own worktree, repository, client config and fake-driver files, and
// nothing of any other run (earlier, kept or later) or of the harness. The run
// directory (wt/<run>) is pinned: everything in it is writable, but not its own entry,
// so the run can neither replace it with a link nor take over its path while the
// judge site holds it away or links it to the judge copy. A process the run leaves
// behind keeps this profile, so it cannot reach a later run or the oracle.
func (ex *executor) sandboxFor(runID string) *sandbox {
	var own []string
	for _, a := range runAreas {
		own = append(own, filepath.Join(ex.cfg.workRoot, a, runID))
	}
	sb := ex.areaSandbox(own...)
	sb.pinned = []string{filepath.Join(ex.cfg.workRoot, "wt", runID)}
	return sb
}

// judgeSandbox is the oracle's containment: its judge copy, the link to it at the run
// directory's path, and nothing of any run's worktree or of the harness.
func (ex *executor) judgeSandbox(s *judgeSite) *sandbox {
	sb := ex.areaSandbox(s.copy)
	sb.links = []string{s.run}
	return sb
}

// sweep kills the run's processes that outlived their process group and fails when
// any survive.
func sweep(marker string, dirs []string, tracked *procSet, iso *Isolation) error {
	killed, alive, err := sweepRunProcesses(marker, dirs, tracked.snapshot())
	iso.EscapedKilled += killed
	if err != nil {
		return fmt.Errorf("find the run's processes: %w", err)
	}
	if len(alive) > 0 {
		return fmt.Errorf("agent processes survived SIGKILL: %v", alive)
	}
	return nil
}

// clientError describes a client failure that is not a timeout or an interrupt: a
// non-zero exit or an error final event. "" means none.
func clientError(exit ClientExit, tr *Transcript) string {
	if exit.TimedOut || exit.Canceled {
		return ""
	}
	var parts []string
	if exit.ExitCode != 0 {
		parts = append(parts, fmt.Sprintf("exit %d", exit.ExitCode))
	}
	if tr != nil && tr.IsError {
		parts = append(parts, "error event: "+firstNonEmpty(truncate([]byte(tr.ErrorText), 200), "(no text)"))
	}
	return strings.Join(parts, "; ")
}

// runOne executes one (task, arm, repetition) in a fresh detached worktree: setup,
// the agent, then the judge. The first failure of any phase ends the run, and the
// run's cleanup runs whatever the outcome.
func (ex *executor) runOne(ctx context.Context, t *Task, arm Arm, rep int, repo, sha string) (rec RunRecord) {
	cfg := ex.cfg
	rec = ex.baseRecord(t, arm, rep, sha)
	if reason := armSkipReason(arm, t, cfg); reason != "" {
		rec.Status, rec.Reason = StatusSkipped, reason
		return rec
	}
	rec.StartedAt = nowUTC()
	defer func() { rec.FinishedAt = nowUTC() }()
	rel := filepath.Join("runs", t.ID, armDir(arm.Name), "r"+strconv.Itoa(rep))
	rec.Artifacts = filepath.ToSlash(rel)
	fail := func(f *runFailure) RunRecord {
		rec.Status, rec.Reason = f.status, f.reason
		if ctx.Err() != nil {
			rec.Status = StatusInterrupted
		}
		return rec
	}
	e := &runEnv{t: t, arm: arm, rec: &rec, art: filepath.Join(cfg.outDir, rel)}
	if err := os.MkdirAll(e.art, 0o755); err != nil {
		return fail(runError(err.Error()))
	}
	e.iso = &Isolation{Containment: cfg.contain, OracleLeakScan: "skipped"}
	rec.Isolation = e.iso
	if f := ex.openRun(e, rep, repo, sha); f != nil {
		return fail(f)
	}
	defer ex.closeRun(e)
	if f := ex.setupPhase(ctx, e); f != nil {
		return fail(f)
	}
	if f := ex.agentPhase(ctx, e); f != nil {
		return fail(f)
	}
	if f := ex.judgePhase(ctx, e); f != nil {
		return fail(f)
	}
	return rec
}

// runFailure ends a run early: its status and reason.
type runFailure struct{ status, reason string }

func runError(reason string) *runFailure { return &runFailure{StatusError, reason} }

// runEnv is one run's harness state, shared by its phases.
type runEnv struct {
	t         *Task
	arm       Arm
	rec       *RunRecord
	iso       *Isolation
	art       string // the run's artifact directory
	runID     string
	marker    string // the run's environment marker
	sb        *sandbox
	wt        *Worktree
	site      *judgeSite
	judgeRun  string
	runDirs   []string
	tracked   *procSet // processes seen in the trees of the run's commands
	baseTree  string   // the snapshot the agent starts from
	configDir string   // the client's configuration, once written
}

// step runs one of the task's commands (setup, verify) in the worktree, contained
// like the agent.
func (e *runEnv) step(ctx context.Context, spec CommandSpec, logName string, def int) CheckResult {
	return check{argv: spec.Cmd, dir: e.wt.Dir, env: spec.Env, extraEnv: []string{e.marker}, sb: e.sb, track: e.tracked,
		timeout: secondsOr(spec.TimeoutSec, def), logPath: filepath.Join(e.art, logName), logRel: logName}.run(ctx)
}

// openRun creates the run's detached worktree and registers what its sweeps and
// cleanup need. Paths the agent can see (its working directory, the workspace id
// derived from it, `git worktree list`) must not reveal the arm: an opaque run id plus
// the repository's own name, identical across arms.
func (ex *executor) openRun(e *runEnv, rep int, repo, sha string) *runFailure {
	cfg := ex.cfg
	e.runID = opaqueRunID(e.t.ID, e.arm.Name, rep)
	marker, err := newRunMarker()
	if err != nil {
		return runError(err.Error())
	}
	e.marker = marker
	e.sb = ex.sandboxFor(e.runID)
	runDir := filepath.Join(cfg.workRoot, "wt", e.runID)
	wt, err := newRunWorktree(repo, sha, filepath.Join(cfg.workRoot, "runrepos", e.runID),
		runDir, repoDirName(ex.corpus, e.t), filepath.Join(cfg.workRoot, "harness", e.runID))
	if err != nil {
		return runError("create worktree: " + err.Error())
	}
	e.wt = wt
	ex.registry.add(wt)
	e.iso.WorktreeDetached = true
	e.judgeRun = filepath.Join(cfg.workRoot, "judge", e.runID)
	e.site = newJudgeSite(wt, e.judgeRun)
	e.runDirs = []string{runDir, e.judgeRun}
	trackRun(marker, e.runDirs...)
	e.tracked = newProcSet()
	return nil
}

// scoreGold scores the task's WS-N30 gold from the run's own evidence: the ranked hits
// its search results carried (the transcript's xMustard results, in order), the line
// ranges its diff wrote (the harness's diff.patch), the paths it changed, the harness's
// own tool-call and wall counts, the recall deliveries of its seeded memories, and the
// fixture-planted secrets that reached the model. The engine lane (code gold) and the
// memory lane (seeded memories) are scored separately; nothing here reads a client's
// self-report.
func (ex *executor) scoreGold(e *runEnv, churn *DiffChurn) (*GoldResult, *GoldResult) {
	t, rec := e.t, e.rec
	if len(t.GoldFiles) == 0 && len(t.GoldSymbols) == 0 && len(t.GoldSpans) == 0 && len(t.GoldEditLocs) == 0 &&
		(t.Memory == nil || len(t.Memory.Seed) == 0) {
		return nil, nil
	}
	var delivered []goldHit
	var results []ToolResult
	toolCalls, xmBytes, deliveries, reduced := 0, 0, 0, 0
	if rec.Transcript != nil {
		results = rec.Transcript.XmResults
		toolCalls = len(results)
		for _, r := range results {
			xmBytes += r.Bytes
			if r.Tool != "search" {
				continue
			}
			hits := goldHitsFromSearch(r.Text, deliveries)
			// A compacted result whose projection carries no hits is the case where
			// the transcript cannot show what the search delivered: count it so the
			// run's coverage reads as a lower bound. A reduced result that still
			// carries hits was read, so it is not counted.
			if len(hits) == 0 && reducedDelivery(r.Text) {
				reduced++
			}
			delivered = append(delivered, hits...)
			deliveries++
		}
	}
	wall := goldWallMS(rec)
	patch, _ := os.ReadFile(filepath.Join(e.art, "diff.patch"))
	code := scoreGold(t, delivered, diffEditSpans(string(patch)), deliveries, churn.Files, toolCalls, wall, xmBytes)
	// A planted secret is attributed to one lane (the first result that carried it
	// verbatim), so one leak is one count and is not also charged to the other lane.
	engineLeaks, memoryLeaks := redactionLeaksByLane(t, results)
	if code != nil {
		code.RedactionLeaks = engineLeaks
		code.ReducedResults = reduced
	}
	// The memory lane exists only where the arm seeded the task's memory; every other
	// arm has no seeded memory to retrieve.
	var mem *GoldResult
	if e.arm.SeedsMemory {
		var seeds []SeedResult
		if rec.Stack != nil {
			seeds = rec.Stack.Seeds
		}
		mem = scoreMemoryGold(t, results, seeds, toolCalls, wall, xmBytes)
	}
	if mem != nil {
		mem.RedactionLeaks = memoryLeaks
	} else if code != nil {
		// The memory lane exists only on an arm that seeded memory. A leak whose first
		// carrier is a recall or ground result has no memory row to land on there, so it
		// is charged to the run's engine row rather than dropped: a planted secret that
		// reached the model must always be counted on exactly one lane.
		code.RedactionLeaks += memoryLeaks
	}
	return code, mem
}

// goldWallMS is the run's agent wall time from the harness's own client exit, nil-safe.
func goldWallMS(rec *RunRecord) int64 {
	if rec.Client == nil {
		return 0
	}
	return rec.Client.WallMS
}

// closeRun is the run's cleanup, whatever its outcome. Nothing the run started may
// outlive it that the sweep can find; the worktree goes back to its path; the judge
// copy holds the staged oracle, so it never outlives the run; and the run directory
// is removed with anything the agent left in it, unless worktrees are kept.
func (ex *executor) closeRun(e *runEnv) {
	cfg, rec, iso := ex.cfg, e.rec, e.iso
	if e.configDir != "" {
		_ = os.RemoveAll(e.configDir)
	}
	if err := sweep(e.marker, e.runDirs, e.tracked, iso); err != nil && (rec.Status == StatusCompleted || rec.Status == StatusClientError) {
		rec.Status, rec.Reason = StatusError, "after the oracle: "+err.Error()
	}
	trackRun("")
	if err := e.site.restore(); err != nil && rec.Reason == "" {
		rec.Reason = "judge cleanup: " + err.Error()
	}
	if err := os.RemoveAll(e.judgeRun); err != nil && rec.Reason == "" {
		rec.Reason = "judge cleanup: " + err.Error()
	}
	if cfg.KeepWorktrees {
		ex.registry.forget(e.wt)
		iso.KeptAt = e.wt.Dir
		return
	}
	_ = os.RemoveAll(filepath.Join(cfg.workRoot, "fake", e.runID))
	if err := ex.registry.remove(e.wt); err != nil && rec.Reason == "" {
		rec.Reason = "worktree cleanup: " + err.Error()
	}
	iso.WorktreeRemoved = e.wt.gone()
}

// setupPhase runs the task's setup steps, then checks that no oracle file is visible
// in the worktree.
func (ex *executor) setupPhase(ctx context.Context, e *runEnv) *runFailure {
	for i, s := range e.t.Setup {
		res := e.step(ctx, s, fmt.Sprintf("setup-%d.log", i), 600)
		e.rec.Setup = append(e.rec.Setup, res)
		if !res.Passed {
			return runError(fmt.Sprintf("setup step %d failed (exit %d)", i, res.ExitCode))
		}
	}
	if err := scanForOracleLeaks(ex.corpus, e.t, e.wt.Dir); err != nil {
		e.iso.OracleLeakScan = "leaked"
		return runError("oracle_visible: " + err.Error())
	}
	e.iso.OracleLeakScan = "clean"
	return nil
}

// agentPhase runs the client on the task, sampled for RSS: the arm's stack or peer
// server, the memory drift, the prompt, then the client under the run's containment
// (this executable's fake agent in a dry run).
func (ex *executor) agentPhase(ctx context.Context, e *runEnv) *runFailure {
	cfg, t, arm, rec := ex.cfg, e.t, e.arm, e.rec
	sampler := startRSSSampler(100*time.Millisecond, filepath.Join(e.art, "rss.jsonl"), cfg.xmNames)
	samplerDone := false
	finishSampler := func() {
		if !samplerDone {
			samplerDone = true
			s := sampler.finish()
			rec.RSS = &s
		}
	}
	defer finishSampler()
	stk, f := ex.startArmStack(ctx, e, sampler)
	if f != nil {
		return f
	}
	if stk != nil {
		defer stk.stop()
	}
	if err := applyDrift(t.Memory, e.wt.Dir); err != nil {
		return runError(err.Error())
	}
	baseTree, err := e.wt.SnapshotTree()
	if err != nil {
		return runError("snapshot: " + err.Error())
	}
	e.baseTree = baseTree
	req, prompt, f := ex.clientRequest(ctx, e, stk, sampler)
	if f != nil {
		return f
	}
	inv, err := ex.driver.Build(req, prompt)
	if err != nil {
		return runError("build client invocation: " + err.Error())
	}
	if cfg.Fake {
		if inv, err = ex.fakeInvocation(inv, t, arm, e.runID); err != nil {
			return runError(err.Error())
		}
	}
	inv.Env = append(inv.Env, e.marker)
	if inv, err = contain(e.sb, inv); err != nil {
		return runError(err.Error())
	}
	sampler.setPhase("agent")
	exit, err := runClient(ctx, ex.driver, inv, e.wt.Dir, prompt, filepath.Join(e.art, "transcript.jsonl"), filepath.Join(e.art, "client.stderr.log"),
		time.Duration(ex.corpus.timeoutSec(t))*time.Second, sampler.setAgentRoot)
	sampler.setPhase("post")
	finishSampler()
	e.tracked.merge(sampler.agentProcesses())
	rec.Client = &exit
	if err != nil {
		return runError("client: " + err.Error())
	}
	if tf, err := os.Open(filepath.Join(e.art, "transcript.jsonl")); err == nil {
		tr := ex.driver.Parse(tf, req.XmServerName)
		tf.Close()
		priceUsage(&tr, cfg.Model, cfg.Pricing)
		rec.Transcript = &tr
	}
	rec.ClientError = clientError(exit, rec.Transcript)
	if exit.Canceled {
		return &runFailure{StatusInterrupted, "interrupted during the agent run"}
	}
	if stk != nil {
		health, promo := stk.finish(ctx)
		rec.Stack.Health = health
		stk.stop()
		if arm.SeedsMemory && rec.Transcript != nil {
			rec.Memory = memoryMetrics(t.ID, t.Memory, rec.Transcript.XmResults, stk.seeds(), promo)
		}
	}
	return nil
}

// startArmStack starts the xMustard stack of an arm that uses one, seeded with the
// task's memory when the arm seeds memory; nil for any other arm.
func (ex *executor) startArmStack(ctx context.Context, e *runEnv, sampler *rssSampler) (stackRun, *runFailure) {
	cfg, rec := ex.cfg, e.rec
	if !e.arm.UsesStack {
		return nil, nil
	}
	var mem *MemorySpec
	if e.arm.SeedsMemory {
		mem = e.t.Memory
	}
	stackDir := filepath.Join(e.art, "stack")
	rec.Stack = &StackInfo{Kind: cfg.Stack.Kind, CoreOnly: cfg.Stack.Kind == StackReal && cfg.Stack.coreOnly()}
	stk, err := startStack(ctx, cfg.Stack, stackStart{runDir: stackDir, worktree: e.wt.Dir, taskID: e.t.ID, memory: mem, sampler: sampler, self: cfg.self,
		sb: e.sb.with(stackDir), marker: e.marker})
	if err != nil {
		rec.Stack.Error = err.Error()
		return nil, runError("start xMustard stack: " + err.Error())
	}
	rec.Stack.WorkspaceID = stk.workspaceID()
	rec.Stack.Seeds = stk.seeds()
	return stk, nil
}

// clientRequest writes the client's configuration directory and prompt and returns
// the driver request: the stack's MCP server (renamed away from an operator server of
// the same name) or the arm's peer, the arm's hooks, and the prompt, whose digest is
// recorded.
func (ex *executor) clientRequest(ctx context.Context, e *runEnv, stk stackRun, sampler *rssSampler) (DriverRequest, string, *runFailure) {
	cfg, arm := ex.cfg, e.arm
	configDir := filepath.Join(cfg.workRoot, "clientcfg", e.runID)
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return DriverRequest{}, "", runError(err.Error())
	}
	e.configDir = configDir
	req := DriverRequest{Arm: arm, Model: cfg.Model, WorkDir: e.wt.Dir, Client: cfg.client(), ConfigDir: configDir,
		UserServers: ex.userServers, XmServerName: "xmustard", ExternalSandbox: cfg.contain == ContainSandbox}
	if arm.NeedsHooks {
		req.HookArgs = cfg.Hooks[cfg.Driver]
	}
	ws := ""
	if stk != nil {
		roots, err := stk.agentPhase(ctx)
		if err != nil {
			return DriverRequest{}, "", runError("xMustard agent phase: " + err.Error())
		}
		sampler.setXmRoots(roots...)
		ws = stk.workspaceID()
		srv := stk.mcpServer()
		if slices.Contains(ex.userServers, srv.Name) {
			// never merge into an operator server of the same name (codex merges -c)
			srv.Name = "xmustard_eval"
		}
		req.XmServerName = srv.Name
		req.Servers = []MCPServer{srv}
		req.PiEnv = stk.piEnv()
	}
	if arm.Peer != "" {
		p, _ := cfg.peer(arm.Peer)
		req.Servers = []MCPServer{{Name: p.Name, Command: p.Command, Args: p.Args, Env: p.Env}}
	}
	prompt := buildPrompt(e.t, arm, ws)
	if err := os.WriteFile(filepath.Join(e.art, "prompt.txt"), []byte(prompt), 0o644); err != nil {
		return DriverRequest{}, "", runError(err.Error())
	}
	ps := sha256.Sum256([]byte(prompt))
	e.rec.PromptSHA256 = hex.EncodeToString(ps[:])
	return req, prompt, nil
}

// judgePhase judges the agent's final tree. The client's group is dead; so must be
// everything else the run started (a command the agent detached with setsid) before
// the tree is judged. From then on the harness reads the tree only while it is held
// where no process of the run can reach it: the agent may have replaced its worktree
// or run directory with a link, and the harness has the operator's rights.
func (ex *executor) judgePhase(ctx context.Context, e *runEnv) *runFailure {
	cfg, corpus, t, rec, iso, site := ex.cfg, ex.corpus, e.t, e.rec, e.iso, e.site
	if err := sweep(e.marker, e.runDirs, e.tracked, iso); err != nil {
		return runError(err.Error())
	}
	held, err := site.hold(e.wt)
	if err != nil {
		return runError(err.Error())
	}
	finalTree, err := held.SnapshotTree()
	if err != nil {
		return runError("snapshot: " + err.Error())
	}
	churn, err := diffChurn(held, e.baseTree, finalTree, filepath.Join(e.art, "diff.patch"))
	if err != nil {
		return runError("diff: " + err.Error())
	}
	rec.Churn = &churn
	rec.Localization = editLocalization(t.GoldFiles, churn.Files)
	rec.Gold, rec.MemoryGold = ex.scoreGold(e, &churn)
	if t.Verify != nil {
		var f *runFailure
		if held, f = ex.verifyPhase(ctx, e, finalTree); f != nil {
			return f
		}
	}
	if ctx.Err() != nil {
		return &runFailure{StatusInterrupted, "interrupted before the oracle"}
	}
	// A corpus file that changed on disk means something escaped containment: the run
	// fails and no further run starts.
	if err := corpus.checkIntegrity(); err != nil {
		ex.aborted = "corpus_changed: " + err.Error()
		return runError(ex.aborted)
	}
	// The oracle judges a copy of the final snapshot that no run's agent, setup or
	// verify profile can reach, through a link at the worktree's own path, so a process
	// of this run that the sweeps did not find can neither change the judged tree nor
	// read the staged oracle.
	if err := site.prepare(held, finalTree); err != nil {
		return runError("judge copy: " + err.Error())
	}
	iso.OracleJudgedCopy = true
	if err := stageOracle(corpus, t, site.judgedWorktree()); err != nil {
		return runError("stage oracle: " + err.Error())
	}
	iso.OracleStagedPost = true
	if err := site.link(); err != nil {
		return runError("judge copy: " + err.Error())
	}
	o := check{argv: t.Oracle.Cmd, dir: e.wt.Dir, env: t.Oracle.Env, extraEnv: []string{e.marker}, sb: ex.judgeSandbox(site), track: e.tracked,
		timeout: secondsOr(t.Oracle.TimeoutSec, 600), logPath: filepath.Join(e.art, "oracle.log"), logRel: "oracle.log"}.run(ctx)
	rec.Oracle = &o
	if ctx.Err() != nil {
		return &runFailure{StatusInterrupted, "interrupted during the oracle"}
	}
	if o.Error != "" {
		return runError("oracle did not run: " + o.Error)
	}
	rec.Resolved = o.Passed
	rec.Status = StatusCompleted
	if cfg.ExcludeClientErrors && rec.ClientError != "" {
		rec.Status, rec.Reason = StatusClientError, "client error (exclude_client_errors): "+rec.ClientError
	}
	return nil
}

// verifyPhase runs the task's visible verify step and holds the tree again. Verify
// runs code the agent wrote, so it is contained like the agent, and it runs after the
// final snapshot: the oracle judges that snapshot, not what verify left. A change
// verify makes is recorded, not undone (the judge copy is reset instead).
func (ex *executor) verifyPhase(ctx context.Context, e *runEnv, finalTree string) (*Worktree, *runFailure) {
	if err := e.site.release(); err != nil {
		return nil, runError(err.Error())
	}
	v := e.step(ctx, *e.t.Verify, "verify.log", 600)
	e.rec.Verify = &v
	if ctx.Err() != nil {
		return nil, &runFailure{StatusInterrupted, "interrupted before the oracle"}
	}
	if err := sweep(e.marker, e.runDirs, e.tracked, e.iso); err != nil {
		return nil, runError("after verify: " + err.Error())
	}
	held, err := e.site.hold(e.wt)
	if err != nil {
		return nil, runError("after verify: " + err.Error())
	}
	afterVerify, err := held.SnapshotTree()
	if err != nil {
		return nil, runError("snapshot: " + err.Error())
	}
	e.iso.VerifyChangedTree = afterVerify != finalTree
	return held, nil
}

// fakeInvocation swaps the client binary for this executable's fake agent and gives
// it the canned solution (a copy outside every hidden path).
func (ex *executor) fakeInvocation(inv Invocation, t *Task, arm Arm, runID string) (Invocation, error) {
	cfg := ex.cfg
	env := append(inv.Env, envAsMain+"=1")
	if t.Reference != nil {
		dir := filepath.Join(cfg.workRoot, "fake", runID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return inv, err
		}
		b, err := ex.corpus.fileBytes(t.Reference.Patch)
		if err != nil {
			return inv, err
		}
		patch := filepath.Join(dir, "solution.patch")
		if err := os.WriteFile(patch, b, 0o644); err != nil {
			return inv, err
		}
		env = append(env, envFakePatch+"="+patch)
	}
	if slices.Contains(cfg.FakeFailArms, arm.Name) {
		env = append(env, envFakeSolve+"=0")
	}
	if len(cfg.fakeProbe) > 0 {
		env = append(env, envFakeProbe+"="+strings.Join(cfg.fakeProbe, "|"))
	}
	if cfg.fakeSleepMS > 0 {
		env = append(env, envFakeSleep+"="+strconv.Itoa(cfg.fakeSleepMS))
	}
	if cfg.fakeExit != 0 {
		env = append(env, envFakeExit+"="+strconv.Itoa(cfg.fakeExit))
	}
	if cfg.fakeDetach {
		env = append(env, envFakeDetach+"=1")
	}
	if cfg.fakeGitConfig != "" {
		env = append(env, envFakeGitConfig+"="+cfg.fakeGitConfig)
	}
	args := append([]string{"fake-agent", "--emulate", cfg.Driver, "--"}, inv.Args...)
	return Invocation{Bin: cfg.self, Args: args, Env: env, Stdin: inv.Stdin}, nil
}

// buildPrompt is the task prompt, the visible verify command, and (xMustard arms
// only) the one line naming the workspace the tools need. The line is the only
// prompt difference between arms and is recorded via prompt_sha256.
func buildPrompt(t *Task, arm Arm, ws string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(t.Prompt))
	if t.Verify != nil {
		b.WriteString("\n\nCheck your change with: " + strings.Join(t.Verify.Cmd, " "))
	}
	if arm.UsesStack && ws != "" {
		b.WriteString("\n\nxMustard tools are available for this repository; use workspace_id \"" + ws + "\".")
	}
	b.WriteString("\n")
	return b.String()
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
