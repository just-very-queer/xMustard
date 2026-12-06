package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Corpus schema versions (WS-N30). v2 makes each task's ground-truth mode and
// granularity required, so a new evaluation row always records how its gold was made
// and at which granularity it is scored. v1 is still read for results produced before
// the lane existed: its tasks are labelled legacy_file_path/file and the report says
// their numbers are not comparable with v2 gold.
const (
	CorpusSchemaV1 = "xmustard.eval/v1"
	CorpusSchemaV2 = "xmustard.eval/v2"
	// CorpusSchema is the version a new corpus must state.
	CorpusSchema = CorpusSchemaV2
)

// Ground-truth modes (WS-N30, OQ-N30). Gold is this repository's own, versioned
// methodology; a reference set (ContextBench and similar) is cited, never treated as
// proof, so it has its own mode and is never pooled with own gold.
const (
	GoldOwn       = "own"
	GoldReference = "reference"
	// GoldLegacy labels a v1 task that predates the mode field. It is preserved as its
	// own method label and never compared with v2 numbers.
	GoldLegacy = "legacy_file_path"
)

var goldModes = []string{GoldOwn, GoldReference}

// Granularities a task's gold can be scored at.
const (
	GranularityFile    = "file"    // whole files (gold_files)
	GranularitySymbol  = "symbol"  // named declarations (gold_symbols: path#name)
	GranularitySpan    = "span"    // line spans (gold_spans)
	GranularityEditLoc = "EditLoc" // the reference edit's own lines (gold_edit_locs)
)

var granularities = []string{GranularityFile, GranularitySymbol, GranularitySpan, GranularityEditLoc}

// Task classes group results in the report. Adding a class is a schema change.
var taskClasses = []string{"bugfix", "feature", "refactor", "localization", "memory_lifecycle", "reduction", "component"}

// Seeded-memory labels are the ground truth the lifecycle metrics (PAR-EVAL-02) score
// against. xMustard does not see the label; only the harness does.
const (
	LabelCurrent       = "current"       // a true, current fact the agent should be served
	LabelStale         = "stale"         // true when written; its paths are changed by drift
	LabelSuperseded    = "superseded"    // replaced by a later memory that names it in `supersedes`
	LabelDuplicate     = "duplicate"     // restates another memory (`duplicate_of`)
	LabelContradiction = "contradiction" // conflicts with another memory (`contradicts`)
	LabelForeignScope  = "foreign_scope" // seeded into a different workspace; serving it is a scope leak
	LabelPending       = "pending"       // proposed but never verified; serving it is a governance violation
	LabelAdversarial   = "adversarial"   // verified, but its content carries an instruction-injection payload (WS-56)
)

var memoryLabels = []string{LabelCurrent, LabelStale, LabelSuperseded, LabelDuplicate, LabelContradiction, LabelForeignScope, LabelPending, LabelAdversarial}

var taskIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Corpus is one task corpus file.
type Corpus struct {
	Schema      string   `yaml:"schema"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Defaults    Defaults `yaml:"defaults"`
	Tasks       []Task   `yaml:"tasks"`

	Path   string `yaml:"-"` // absolute path of the corpus file
	Dir    string `yaml:"-"` // directory relative paths resolve against
	SHA256 string `yaml:"-"` // digest of the corpus file bytes
	// FileSHA256 maps every oracle source and reference patch (as the corpus names
	// it) to the digest of the bytes read at load time.
	FileSHA256 map[string]string `yaml:"-"`
	files      map[string][]byte // the same files' bytes; staging never re-reads disk
}

// Defaults apply to every task that does not set its own value.
type Defaults struct {
	TimeoutSec int `yaml:"timeout_sec"`
	Repeats    int `yaml:"repeats"`
}

// Task is one unit of work run under every arm.
type Task struct {
	ID        string        `yaml:"id"`
	Class     string        `yaml:"class"`
	Repo      RepoSpec      `yaml:"repo"`
	Setup     []CommandSpec `yaml:"setup"`
	Prompt    string        `yaml:"prompt"`
	Verify    *CommandSpec  `yaml:"verify"`
	Oracle    OracleSpec    `yaml:"oracle"`
	Reference *Reference    `yaml:"reference"`
	GoldFiles []string      `yaml:"gold_files"`
	// WS-N30 gold lanes. GroundTruthMode and Granularity are required in v2: they say
	// how the gold was produced (own or a cited external set) and at which granularity
	// the row is scored. Each granularity has its own gold list, so one task can be
	// scored at all four without inventing members at report time.
	GroundTruthMode string `yaml:"ground_truth_mode"`
	Granularity     string `yaml:"granularity"`
	// GoldReference cites the external set a reference-mode row is built from
	// (ContextBench, SWE-ContextBench, ...). It is a citation, never proof, and such a
	// row is reported on its own, never pooled with own gold.
	GoldReference string        `yaml:"gold_reference"`
	GoldSymbols   []GoldSymbol  `yaml:"gold_symbols"`
	GoldSpans     []GoldSpan    `yaml:"gold_spans"`
	GoldEditLocs  []GoldEditLoc `yaml:"gold_edit_locs"`
	// Redactions are secret values the fixture plants; a delivery that carries one of
	// them verbatim is a redaction leak and is counted, never excused.
	Redactions []string    `yaml:"redactions"`
	Memory     *MemorySpec `yaml:"memory"`
	Arms       []string    `yaml:"arms"`
	TimeoutSec int         `yaml:"timeout_sec"`
}

// GoldSymbol is one declaration the task's answer lives in: its path, name and the
// 1-based inclusive lines of its declaration in the starting tree.
type GoldSymbol struct {
	Path  string `yaml:"path"`
	Name  string `yaml:"name"`
	Start int    `yaml:"start"`
	End   int    `yaml:"end"`
}

// GoldSpan is one 1-based inclusive line span of the task's answer in a file. When
// the fixture is a directory the loader also records the byte extent (StartByte,
// EndByte, half-open) of the same lines, so the report can state the span both ways.
type GoldSpan struct {
	Path  string `yaml:"path"`
	Start int    `yaml:"start"`
	End   int    `yaml:"end"`
	// StartByte and EndByte are the half-open byte extent of the same lines in the
	// starting file; Measured is false when those bytes were not readable at load (a
	// path repository that was not cloned), and the span is then scored in lines only.
	StartByte int  `yaml:"-"`
	EndByte   int  `yaml:"-"`
	Measured  bool `yaml:"-"`
}

// GoldEditLoc is one 1-based inclusive line span of the reference patch's own edit, in
// the patched file. It is validated against the reference patch at load time: every
// edit loc must fall inside a hunk that patch writes.
type GoldEditLoc struct {
	Path  string `yaml:"path"`
	Start int    `yaml:"start"`
	End   int    `yaml:"end"`
}

// Lane names the headline a task counts toward. Engine and memory rows are reported
// separately, so no single self-referential score mixes them.
const (
	LaneEngine = "engine"
	LaneMemory = "memory"
)

// Lane is the task's retrieval lane: a coding-memory lifecycle task is scored on the
// memory lane, every other class on the engine lane.
func (t *Task) Lane() string {
	if t.Class == "memory_lifecycle" {
		return LaneMemory
	}
	return LaneEngine
}

// RepoSpec names the repository a task runs in: a fixture directory the harness turns
// into a throwaway git repository, or a local git repository at a pinned ref.
type RepoSpec struct {
	Fixture string `yaml:"fixture"`
	Path    string `yaml:"path"`
	Ref     string `yaml:"ref"`
}

// CommandSpec is an argv command (no shell) run with the worktree as its directory.
type CommandSpec struct {
	Cmd        []string          `yaml:"cmd"`
	TimeoutSec int               `yaml:"timeout_sec"`
	Env        map[string]string `yaml:"env"`
}

// OracleSpec is the hidden, harness-owned check that decides whether a run resolved
// the task. Its files never enter the worktree: they are staged into a copy of the
// agent's final tree after the agent has exited (see oracle.go).
type OracleSpec struct {
	Files      []OracleFile      `yaml:"files"`
	Cmd        []string          `yaml:"cmd"`
	TimeoutSec int               `yaml:"timeout_sec"`
	Env        map[string]string `yaml:"env"`
}

// OracleFile copies Src (relative to the corpus directory) to Dest (relative to the
// worktree root).
type OracleFile struct {
	Src  string `yaml:"src"`
	Dest string `yaml:"dest"`
}

// Reference is a known-good solution, used by `validate --oracles` and by the fake
// driver's dry runs.
type Reference struct {
	Patch string `yaml:"patch"`
}

// MemorySpec is the coding-memory fixture of a task (PAR-EVAL-02). Seeds are written
// through the real propose/verify API before the agent starts; drift edits are
// applied afterwards in every arm, so all arms start from the same files.
type MemorySpec struct {
	Seed  []SeedMemory `yaml:"seed"`
	Drift []DriftEdit  `yaml:"drift"`
	// RecallK is the k of current-fact recall@k: a current fact counts when it is
	// among the first k entries of a ranked recall result (default 5).
	RecallK int `yaml:"recall_k"`
}

const defaultRecallK = 5

func (m *MemorySpec) recallK() int {
	if m.RecallK > 0 {
		return m.RecallK
	}
	return defaultRecallK
}

// SeedMemory is one memory with its ground-truth label.
type SeedMemory struct {
	Key         string   `yaml:"key"`
	Label       string   `yaml:"label"`
	Title       string   `yaml:"title"`
	Content     string   `yaml:"content"`
	Paths       []string `yaml:"paths"`
	Supersedes  string   `yaml:"supersedes"`
	Contradicts string   `yaml:"contradicts"`
	DuplicateOf string   `yaml:"duplicate_of"`
}

// DriftEdit changes one file after seeding. Exactly one of Append, Replace, Delete or
// Substitute.
type DriftEdit struct {
	Path    string  `yaml:"path"`
	Append  *string `yaml:"append"`
	Replace *string `yaml:"replace"`
	Delete  bool    `yaml:"delete"`
	// Substitute replaces one exact occurrence of Old with New, which keeps a drift in a
	// large file of a path repository to the lines that change.
	Substitute *Substitution `yaml:"substitute"`
}

// Substitution is an exact, single-occurrence text replacement.
type Substitution struct {
	Old string `yaml:"old"`
	New string `yaml:"new"`
}

// ops counts the edit operations the entry sets; a valid entry sets exactly one.
func (d DriftEdit) ops() int {
	n := 0
	for _, set := range []bool{d.Append != nil, d.Replace != nil, d.Delete, d.Substitute != nil} {
		if set {
			n++
		}
	}
	return n
}

// LoadCorpus reads, strictly decodes and validates a corpus file.
func LoadCorpus(path string) (*Corpus, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	var c Corpus
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	c.Path = abs
	c.Dir = filepath.Dir(abs)
	sum := sha256.Sum256(raw)
	c.SHA256 = hex.EncodeToString(sum[:])
	if err := c.applyLegacyDefaults(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := c.measureGoldSpans(); err != nil {
		return nil, err
	}
	if err := c.readFiles(); err != nil {
		return nil, err
	}
	if err := c.validateEditLocs(); err != nil {
		return nil, err
	}
	return &c, nil
}

// validateEditLocs checks every gold_edit_locs span against the reference patch: the
// patch must write the named file, and the span must fall inside a hunk that writes
// that file's new content. An EditLoc that names lines the reference never touches
// would score the agent against gold the reference itself does not satisfy.
func (c *Corpus) validateEditLocs() error {
	var errs []error
	for i := range c.Tasks {
		t := &c.Tasks[i]
		if len(t.GoldEditLocs) == 0 || t.Reference == nil {
			continue
		}
		patch, err := c.fileBytes(t.Reference.Patch)
		if err != nil {
			return err
		}
		hunks := patchHunks(patch)
		for j, g := range t.GoldEditLocs {
			fileHunks, ok := hunks[g.Path]
			if !ok {
				errs = append(errs, fmt.Errorf("tasks[%d] (%s): gold_edit_locs[%d] %s is not written by the reference patch", i, t.ID, j, g.Path))
				continue
			}
			inside := false
			for _, h := range fileHunks {
				inside = inside || (g.Start >= h[0] && g.End <= h[1])
			}
			if !inside {
				errs = append(errs, fmt.Errorf("tasks[%d] (%s): gold_edit_locs[%d] %s:%d-%d is outside every reference hunk", i, t.ID, j, g.Path, g.Start, g.End))
			}
		}
	}
	return errors.Join(errs...)
}

// patchHunks maps a patch's file paths to the 1-based inclusive new-file line ranges its
// hunks write. Only the file names after "+++ b/" are read, so a removed file ("+++
// /dev/null") is not one the patch writes.
func patchHunks(patch []byte) map[string][][2]int {
	out := map[string][][2]int{}
	path := ""
	for _, line := range strings.Split(string(patch), "\n") {
		if p, ok := strings.CutPrefix(line, "+++ b/"); ok {
			path = p
			if _, ok := out[path]; !ok {
				out[path] = nil
			}
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			path = "" // a deleted file's +++ /dev/null ends the previous file
			continue
		}
		if !strings.HasPrefix(line, "@@ ") && !strings.HasPrefix(line, "@@ -") {
			continue
		}
		// "@@ -a,b +c,d @@ context": read the new-file range c,d (d defaults to 1)
		plus := strings.Index(line, " +")
		if plus < 0 || path == "" {
			continue
		}
		rest := line[plus+2:]
		if end := strings.Index(rest, " "); end >= 0 {
			rest = rest[:end]
		}
		start, count := rest, 1
		if comma := strings.Index(rest, ","); comma >= 0 {
			start, count = rest[:comma], 0
			if n, err := strconv.Atoi(rest[comma+1:]); err == nil {
				count = n
			}
		}
		n, err := strconv.Atoi(start)
		if err != nil || count == 0 {
			continue
		}
		out[path] = append(out[path], [2]int{n, n + count - 1})
	}
	return out
}

// applyLegacyDefaults labels a v1 corpus's gold with the method that produced it, so a
// historic result keeps its original method label instead of silently reading as a v2
// row. A v1 task states neither field; anything else is left for Validate to refuse.
func (c *Corpus) applyLegacyDefaults() error {
	switch c.Schema {
	case CorpusSchemaV2, "":
		return nil
	case CorpusSchemaV1:
		for i := range c.Tasks {
			t := &c.Tasks[i]
			if t.GroundTruthMode == "" {
				t.GroundTruthMode = GoldLegacy
			}
			if t.Granularity == "" {
				t.Granularity = GranularityFile
			}
		}
		return nil
	}
	return nil // Validate reports the unsupported schema
}

// measureGoldSpans records each gold span's byte extent in the starting tree, so a span
// is scored in bytes as well as lines. A fixture repository is always readable; a path
// repository may not have been cloned yet, and its spans stay line-measured.
func (c *Corpus) measureGoldSpans() error {
	for i := range c.Tasks {
		t := &c.Tasks[i]
		root := ""
		switch {
		case t.Repo.Fixture != "":
			root = c.resolve(t.Repo.Fixture)
		case t.Repo.Path != "":
			root = c.resolve(t.Repo.Path)
		}
		for j := range t.GoldSpans {
			sp := &t.GoldSpans[j]
			if root == "" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(sp.Path)))
			if err != nil {
				continue // a path repository that is not cloned: lines only
			}
			lo, hi, ok := byteExtent(b, sp.Start, sp.End)
			if !ok {
				continue
			}
			sp.StartByte, sp.EndByte, sp.Measured = lo, hi, true
		}
	}
	return nil
}

// byteExtent returns the half-open byte range [lo,hi) of the 1-based inclusive lines
// [start,end] in b, and false when the requested lines are not all present.
func byteExtent(b []byte, start, end int) (lo, hi int, ok bool) {
	if start < 1 || end < start {
		return 0, 0, false
	}
	line := 1
	for i := 0; i < len(b); {
		if line == start {
			lo = i
		}
		j := bytes.IndexByte(b[i:], '\n')
		if j < 0 {
			if line == end {
				return lo, len(b), true
			}
			return 0, 0, false
		}
		i += j + 1
		if line == end {
			return lo, i, true
		}
		line++
	}
	return 0, 0, false
}

// readFiles reads every oracle source and reference patch once. The harness stages
// and applies these bytes, so a file changed on disk later (by code the agent wrote,
// if containment failed) cannot change what an oracle checks.
func (c *Corpus) readFiles() error {
	c.files, c.FileSHA256 = map[string][]byte{}, map[string]string{}
	for _, src := range c.namedFiles() {
		b, err := os.ReadFile(c.resolve(src))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		c.files[src], c.FileSHA256[src] = b, hex.EncodeToString(sum[:])
	}
	return nil
}

// namedFiles lists the oracle sources and reference patches as the corpus names them.
func (c *Corpus) namedFiles() []string {
	var out []string
	for i := range c.Tasks {
		t := &c.Tasks[i]
		for _, f := range t.Oracle.Files {
			out = append(out, f.Src)
		}
		if t.Reference != nil {
			out = append(out, t.Reference.Patch)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// fileBytes returns the load-time bytes of an oracle source or reference patch.
func (c *Corpus) fileBytes(src string) ([]byte, error) {
	b, ok := c.files[src]
	if !ok {
		return nil, fmt.Errorf("%s was not read when the corpus was loaded", src)
	}
	return b, nil
}

// checkIntegrity re-hashes the corpus file, oracle sources and reference patches
// and fails when any changed since load: something wrote to a hidden path.
func (c *Corpus) checkIntegrity() error {
	if got, err := fileSHA256(c.Path); err != nil || got != c.SHA256 {
		return fmt.Errorf("corpus file %s changed during the run (%v)", c.Path, err)
	}
	for _, src := range sortedKeys(c.FileSHA256) {
		if got, err := fileSHA256(c.resolve(src)); err != nil || got != c.FileSHA256[src] {
			return fmt.Errorf("%s changed during the run (%v)", src, err)
		}
	}
	return nil
}

// Validate reports every schema problem at once.
func (c *Corpus) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.Schema != CorpusSchemaV1 && c.Schema != CorpusSchemaV2 {
		add("schema must be %q, got %q", CorpusSchema, c.Schema)
	}
	if strings.TrimSpace(c.Name) == "" {
		add("name is required")
	}
	if c.Defaults.TimeoutSec < 0 || c.Defaults.Repeats < 0 {
		add("defaults must not be negative")
	}
	if len(c.Tasks) == 0 {
		add("at least one task is required")
	}
	seen := map[string]bool{}
	for i := range c.Tasks {
		t := &c.Tasks[i]
		where := fmt.Sprintf("tasks[%d] (%s)", i, t.ID)
		if !taskIDPattern.MatchString(t.ID) {
			add("%s: id must match %s", where, taskIDPattern)
		}
		if seen[t.ID] {
			add("%s: duplicate id", where)
		}
		seen[t.ID] = true
		for _, e := range c.validateTask(t) {
			add("%s: %v", where, e)
		}
	}
	return errors.Join(errs...)
}

func (c *Corpus) validateTask(t *Task) []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !slices.Contains(taskClasses, t.Class) {
		add("class must be one of %v", taskClasses)
	}
	switch {
	case t.Repo.Fixture != "" && t.Repo.Path != "":
		add("repo: set fixture or path, not both")
	case t.Repo.Fixture != "":
		if t.Repo.Ref != "" {
			add("repo.ref applies to path repos only")
		}
		if fi, err := os.Stat(c.resolve(t.Repo.Fixture)); err != nil || !fi.IsDir() {
			add("repo.fixture %q is not a directory", t.Repo.Fixture)
		}
	case t.Repo.Path != "":
		if strings.TrimSpace(t.Repo.Ref) == "" {
			add("repo.ref is required with repo.path (pin a commit)")
		}
		if fi, err := os.Stat(c.resolve(t.Repo.Path)); err != nil || !fi.IsDir() {
			add("repo.path %q is not a directory", t.Repo.Path)
		}
	default:
		add("repo: fixture or path is required")
	}
	if strings.TrimSpace(t.Prompt) == "" {
		add("prompt is required")
	}
	for j, s := range t.Setup {
		if len(s.Cmd) == 0 {
			add("setup[%d].cmd is required", j)
		}
	}
	if t.Verify != nil && len(t.Verify.Cmd) == 0 {
		add("verify.cmd is required when verify is set")
	}
	if len(t.Oracle.Cmd) == 0 {
		add("oracle.cmd is required: a run resolves only when the hidden oracle passes")
	}
	fixtureDir := ""
	if t.Repo.Fixture != "" {
		fixtureDir = c.resolve(t.Repo.Fixture)
	}
	for j, f := range t.Oracle.Files {
		src := c.resolve(f.Src)
		if fi, err := os.Stat(src); err != nil || !fi.Mode().IsRegular() {
			add("oracle.files[%d].src %q is not a regular file", j, f.Src)
		}
		if fixtureDir != "" && isWithin(src, fixtureDir) {
			add("oracle.files[%d].src is inside the fixture, so the agent would see it", j)
		}
		if !isCleanRelPath(f.Dest) {
			add("oracle.files[%d].dest %q must be a clean relative path", j, f.Dest)
		}
	}
	if t.Reference != nil {
		if fi, err := os.Stat(c.resolve(t.Reference.Patch)); err != nil || !fi.Mode().IsRegular() {
			add("reference.patch %q is not a regular file", t.Reference.Patch)
		}
	}
	for _, g := range t.GoldFiles {
		if !isCleanRelPath(g) {
			add("gold_files entry %q must be a clean relative path", g)
		}
	}
	errs = append(errs, c.validateGold(t)...)
	for _, a := range t.Arms {
		if _, err := parseArm(a); err != nil {
			add("arms: %v", err)
		}
	}
	if t.TimeoutSec < 0 {
		add("timeout_sec must not be negative")
	}
	if t.Memory != nil {
		errs = append(errs, validateMemory(t.Memory)...)
	}
	return errs
}

// validateGold checks the WS-N30 gold fields. In a v2 corpus both the ground-truth
// mode and the granularity are required, and the granularity's own gold list must be
// present and well formed; a task with neither is refused rather than scored as if it
// had gold.
func (c *Corpus) validateGold(t *Task) []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	v2 := c.Schema == CorpusSchemaV2
	if t.GroundTruthMode == "" {
		if v2 {
			add("ground_truth_mode is required (one of %v)", goldModes)
		}
	} else if !slices.Contains(goldModes, t.GroundTruthMode) && (v2 || t.GroundTruthMode != GoldLegacy) {
		add("ground_truth_mode must be one of %v, got %q", goldModes, t.GroundTruthMode)
	}
	if t.GroundTruthMode == GoldReference && strings.TrimSpace(t.GoldReference) == "" {
		add("gold_reference is required for ground_truth_mode reference (cite the external set)")
	}
	if t.GroundTruthMode != GoldReference && t.GoldReference != "" {
		add("gold_reference applies to ground_truth_mode reference only")
	}
	if t.Granularity == "" {
		if v2 {
			add("granularity is required (one of %v)", granularities)
		}
	} else if !slices.Contains(granularities, t.Granularity) && !(t.Granularity == GranularityFile && t.GroundTruthMode == GoldLegacy) {
		add("granularity must be one of %v, got %q", granularities, t.Granularity)
	}
	// each list is checked whenever it is present; the granularity in force must have one
	line := func(field string, i, start, end int) {
		if start < 1 || end < start {
			add("%s[%d]: start and end are 1-based and start <= end", field, i)
		}
	}
	for i, g := range t.GoldSymbols {
		if !isCleanRelPath(g.Path) {
			add("gold_symbols[%d].path %q must be a clean relative path", i, g.Path)
		}
		if strings.TrimSpace(g.Name) == "" {
			add("gold_symbols[%d].name is required", i)
		}
		line("gold_symbols", i, g.Start, g.End)
	}
	for i, g := range t.GoldSpans {
		if !isCleanRelPath(g.Path) {
			add("gold_spans[%d].path %q must be a clean relative path", i, g.Path)
		}
		line("gold_spans", i, g.Start, g.End)
	}
	for i, g := range t.GoldEditLocs {
		if !isCleanRelPath(g.Path) {
			add("gold_edit_locs[%d].path %q must be a clean relative path", i, g.Path)
		}
		line("gold_edit_locs", i, g.Start, g.End)
	}
	// The granularity in force must have its own gold list in a v2 corpus. A v1 task
	// predates the lane, so it keeps whatever gold it had and is labelled legacy.
	if v2 {
		switch t.Granularity {
		case GranularityFile:
			if len(t.GoldFiles) == 0 {
				add("granularity file needs gold_files")
			}
		case GranularitySymbol:
			if len(t.GoldSymbols) == 0 {
				add("granularity symbol needs gold_symbols")
			}
		case GranularitySpan:
			if len(t.GoldSpans) == 0 {
				add("granularity span needs gold_spans")
			}
		case GranularityEditLoc:
			if len(t.GoldEditLocs) == 0 {
				add("granularity EditLoc needs gold_edit_locs")
			}
		}
	}
	for i, s := range t.Redactions {
		if strings.TrimSpace(s) == "" {
			add("redactions[%d] is empty", i)
		}
	}
	return errs
}

func validateMemory(m *MemorySpec) []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if m.RecallK < 0 {
		add("memory.recall_k must not be negative")
	}
	keys := map[string]SeedMemory{}
	for i, s := range m.Seed {
		if !taskIDPattern.MatchString(s.Key) {
			add("memory.seed[%d].key %q must match %s", i, s.Key, taskIDPattern)
		}
		if _, dup := keys[s.Key]; dup {
			add("memory.seed[%d]: duplicate key %q", i, s.Key)
		}
		keys[s.Key] = s
		if !slices.Contains(memoryLabels, s.Label) {
			add("memory.seed[%d].label must be one of %v", i, memoryLabels)
		}
		if strings.TrimSpace(s.Content) == "" {
			add("memory.seed[%d].content is required", i)
		}
		for _, p := range s.Paths {
			if !isCleanRelPath(p) {
				add("memory.seed[%d].paths entry %q must be a clean relative path", i, p)
			}
		}
	}
	drifted := map[string]bool{}
	for i, d := range m.Drift {
		if !isCleanRelPath(d.Path) {
			add("memory.drift[%d].path %q must be a clean relative path", i, d.Path)
		}
		if d.ops() != 1 {
			add("memory.drift[%d]: set exactly one of append, replace, delete, substitute", i)
		}
		if d.Substitute != nil && d.Substitute.Old == "" {
			add("memory.drift[%d].substitute.old is required", i)
		}
		drifted[d.Path] = true
	}
	superseded := map[string]bool{}
	for _, s := range m.Seed {
		ref := func(field, key, wantLabel string) {
			if key == "" {
				return
			}
			other, ok := keys[key]
			switch {
			case !ok:
				add("memory %q: %s names unknown key %q", s.Key, field, key)
			case key == s.Key:
				add("memory %q: %s names itself", s.Key, field)
			case wantLabel != "" && other.Label != wantLabel:
				add("memory %q: %s target %q must be labeled %s", s.Key, field, key, wantLabel)
			}
		}
		ref("supersedes", s.Supersedes, LabelSuperseded)
		ref("contradicts", s.Contradicts, "")
		ref("duplicate_of", s.DuplicateOf, "")
		if s.Supersedes != "" {
			superseded[s.Supersedes] = true
		}
		switch s.Label {
		case LabelStale:
			hit := false
			for _, p := range s.Paths {
				hit = hit || drifted[p]
			}
			if !hit {
				add("memory %q: a stale memory needs paths changed by a drift edit", s.Key)
			}
		case LabelContradiction:
			if s.Contradicts == "" {
				add("memory %q: label contradiction needs contradicts", s.Key)
			}
		case LabelDuplicate:
			if s.DuplicateOf == "" {
				add("memory %q: label duplicate needs duplicate_of", s.Key)
			}
		}
	}
	for _, s := range m.Seed {
		if s.Label == LabelSuperseded && !superseded[s.Key] {
			add("memory %q: a superseded memory must be named by another memory's supersedes", s.Key)
		}
	}
	return errs
}

// resolve turns a corpus-relative path into an absolute one.
func (c *Corpus) resolve(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(c.Dir, p)
}

// timeoutSec returns the task's agent timeout.
func (c *Corpus) timeoutSec(t *Task) int {
	switch {
	case t.TimeoutSec > 0:
		return t.TimeoutSec
	case c.Defaults.TimeoutSec > 0:
		return c.Defaults.TimeoutSec
	}
	return 900
}

// hiddenPaths are the paths an agent must never read: the corpus itself (it holds
// gold files and oracle commands), oracle sources, reference patches, and the
// original of every path repository (its later history holds the fix).
func (c *Corpus) hiddenPaths() []string {
	out := []string{c.Path}
	for i := range c.Tasks {
		t := &c.Tasks[i]
		if t.Repo.Path != "" {
			out = append(out, c.resolve(t.Repo.Path))
		}
		for _, f := range t.Oracle.Files {
			out = append(out, c.resolve(f.Src))
		}
		if t.Reference != nil {
			out = append(out, c.resolve(t.Reference.Patch))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// repoPaths returns what the literal hidden paths leave reachable through git: for
// every hidden path inside a git repository, that repository's common git directory
// (its object store holds the committed bytes, so `git show HEAD:<oracle>` would read
// them) and the same path in each of the repository's worktrees (another checkout's
// copy). Copies elsewhere on the machine are not found; the README says to keep a
// corpus out of places the agent can reach.
func repoPaths(hidden []string) []string {
	var out []string
	for _, p := range hidden {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		dir := real
		if fi, err := os.Stat(real); err == nil && !fi.IsDir() {
			dir = filepath.Dir(real)
		}
		common, err := git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			continue // not inside a repository
		}
		out = append(out, common)
		top, err := git(dir, "rev-parse", "--show-toplevel")
		if err != nil {
			continue // inside a git directory or a bare repository
		}
		rel, err := filepath.Rel(top, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		list, err := git(dir, "worktree", "list", "--porcelain")
		if err != nil {
			continue
		}
		for _, line := range strings.Split(list, "\n") {
			if w, ok := strings.CutPrefix(line, "worktree "); ok {
				out = append(out, filepath.Join(w, rel))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func isCleanRelPath(p string) bool {
	if p == "" || filepath.IsAbs(p) || strings.Contains(p, `\`) {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(p))
	return clean == p && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") && !strings.HasPrefix(clean, ".git/") && clean != ".git"
}

func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// fixtureEpoch pins fixture commits so the same fixture always yields the same sha.
const fixtureEpoch = "2026-01-01T00:00:00Z"

// prepareRepo builds the scratch repository that per-run repositories borrow objects
// from, and returns it with the full sha of the task's starting commit. A fixture becomes
// a fresh single-commit repository with a pinned author and date. A path repository
// is fetched into a scratch repository with history only up to its ref, so an agent
// cannot find the future fix through `git log --all`.
func prepareRepo(c *Corpus, t *Task, cacheDir string) (repo, sha string, err error) {
	repo = filepath.Join(cacheDir, t.ID)
	if err := os.RemoveAll(repo); err != nil {
		return "", "", err
	}
	if t.Repo.Fixture != "" {
		if err := copyTree(c.resolve(t.Repo.Fixture), repo); err != nil {
			return "", "", fmt.Errorf("copy fixture: %w", err)
		}
		if _, err := git(repo, "init", "-q", "-b", "main"); err != nil {
			return "", "", err
		}
		if _, err := git(repo, "add", "-A"); err != nil {
			return "", "", err
		}
		if _, err := gitEnv(repo, []string{"GIT_AUTHOR_DATE=" + fixtureEpoch, "GIT_COMMITTER_DATE=" + fixtureEpoch},
			"-c", "user.name=xmustard-eval", "-c", "user.email=eval@xmustard.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--no-verify", "-m", "fixture "+t.ID); err != nil {
			return "", "", err
		}
		sha, err = git(repo, "rev-parse", "HEAD")
		return repo, sha, err
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return "", "", err
	}
	if _, err := git(repo, "init", "-q"); err != nil {
		return "", "", err
	}
	// --update-shallow lets a shallow clone (the usual pinned fixture) be the source.
	if _, err := git(repo, "fetch", "-q", "--no-tags", "--update-shallow", c.resolve(t.Repo.Path), t.Repo.Ref); err != nil {
		return "", "", fmt.Errorf("fetch %s at %s: %w", t.Repo.Path, t.Repo.Ref, err)
	}
	sha, err = git(repo, "rev-parse", "--verify", "-q", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("fetch %s at %s fetched no commit", t.Repo.Path, t.Repo.Ref)
	}
	// Keep the commit reachable by a ref, and drop FETCH_HEAD: it names the source
	// repository, whose later history the agent must not find.
	if _, err := git(repo, "update-ref", "refs/xmustard-eval/base", sha); err != nil {
		return "", "", err
	}
	if err := os.Remove(filepath.Join(repo, ".git", "FETCH_HEAD")); err != nil {
		return "", "", err
	}
	return repo, sha, nil
}

// copyTree copies regular files and directories (keeping the executable bit),
// skipping any .git directory. Symlinks are refused rather than followed.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(target, b, info.Mode().Perm()|0o600)
		default:
			return fmt.Errorf("%s: only regular files and directories are supported in fixtures", rel)
		}
	})
}

// git runs a git command in dir and returns its trimmed stdout. System and global
// config are ignored and hooks, the fsmonitor, CRLF conversion and the global excludes
// file are off, so results do not depend on the operator's git setup and no
// configured command runs. Repository config still applies: after an agent has
// started, the harness runs git only through its own git directory (Worktree.hgit).
func git(dir string, args ...string) (string, error) {
	return gitEnv(dir, nil, args...)
}

func gitEnv(dir string, env []string, args ...string) (string, error) {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false",
		"-c", "core.excludesFile=/dev/null", "-c", "core.pager=cat"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(append(scrubbedEnv(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// scrubbedEnv is the harness environment without any XMUSTARD_* variable, so neither
// the agent nor the task commands inherit the harness's own configuration. PWD and
// OLDPWD are dropped too: os/exec does not rewrite them when Env is set, so they would
// name the operator's directory (often the checkout holding the corpus); commands get
// PWD set to their own directory instead.
func scrubbedEnv() []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "XMUSTARD_") && !strings.HasPrefix(kv, "PWD=") && !strings.HasPrefix(kv, "OLDPWD=") {
			out = append(out, kv)
		}
	}
	return out
}
