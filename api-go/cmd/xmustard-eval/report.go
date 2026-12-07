package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"xmustard/api-go/internal/runverdict"
	"xmustard/api-go/internal/workspaceops"
)

// The report is a pure function of eval.json and runs.jsonl: records are sorted, the
// bootstrap is seeded from the run config, and nothing reads the clock, so the same
// inputs always produce byte-identical report.json and report.md. The statistics are
// memory_harness.go's (CompareArms: exact McNemar + paired bootstrap), reused as is,
// on task-level pairs: repetitions of one task are not independent, so they are
// aggregated per (task, arm) before pairing (see taskAggregation).
//
// A number that was not measured is never reported as 0: token medians and deltas
// use only runs whose client reported session usage in its final event, costs only
// session costs, and stale-memory harm is n/a when no failing memory run has a
// completed no-memory partner.

// taskAggregation is the pre-registered pairing rule, stated in every comparison.
const taskAggregation = "task-level pairs: a task counts as solved for an arm when a strict majority of its completed repetitions resolved (use an odd repeat count); continuous deltas pair per-task medians; bootstrap resamples tasks"

const reportSchema = "xmustard.eval.report/v2"

// MethodLabels says what a report's numbers were made with, so a v2 report is never
// read as a v1 one. A v1 corpus's tasks keep the legacy_file_path/file label and the
// report states that their gold is not the four-granularity v2 gold (WS-N30).
const (
	methodV2     = "xmustard.eval/v2 four-granularity gold (own, versioned; ContextBench cited as reference, not proof)"
	methodLegacy = "xmustard.eval/v1 legacy file/path gold: not comparable with v2 numbers"
)

// Report is report.json.
type Report struct {
	Schema        string          `json:"schema"`
	Corpus        string          `json:"corpus"`
	CorpusSHA256  string          `json:"corpus_sha256"`
	CorpusSchema  string          `json:"corpus_schema"`
	MethodLabel   string          `json:"method_label"`
	Driver        string          `json:"driver"`
	Model         string          `json:"model"`
	ClientVersion string          `json:"client_version"`
	DryRun        bool            `json:"dry_run"`
	Interrupted   bool            `json:"interrupted,omitempty"`
	Stack         string          `json:"stack"`
	Containment   string          `json:"containment"`
	Seed          int64           `json:"seed"`
	Repeats       int             `json:"repeats"`
	ReferenceArm  string          `json:"reference_arm"`
	Arms          []string        `json:"arms"`
	Threshold     ThresholdConfig `json:"threshold"`
	Counts        map[string]int  `json:"counts"`
	// Verdicts counts every run by its canonical verdict_v2 (WS-N26). Runs is the number
	// classified, which is every run in the set; DenominatorCounted is the number the
	// paired statistics count, and it is decided by the legacy status alone.
	Verdicts     VerdictCounts   `json:"verdicts"`
	Warnings     []string        `json:"warnings,omitempty"`
	ArmSummaries []ArmSummary    `json:"arm_summaries"`
	TaskMedians  []TaskArmMedian `json:"task_medians"`
	Comparisons  []Comparison    `json:"comparisons"`
	ByClass      []ClassSummary  `json:"by_class"`
	Memory       []MemorySummary `json:"memory_lifecycle,omitempty"`
	// GoldHeadlines has one line per lane, then per (lane, engine, granularity): the
	// engine lane scores code gold and the memory lane scores the task's seeded memories
	// from the run's recall deliveries, and they never combine into a single
	// self-referential score.
	GoldHeadlines []GoldHeadline    `json:"gold_headlines,omitempty"`
	NotCompleted  []NotCompletedRun `json:"not_completed"`
	// InfraFailures is the post-hoc infrastructure classification. It never changes a
	// count above: every id it names is still counted by its legacy status.
	InfraFailures InfraFailures  `json:"infra_failures"`
	RSSGate       RSSGateSummary `json:"rss_gate"`
	// WS-N31 provenance. Dataset is the manifest's block with the run placed in its
	// decontamination window and the comparability verdict computed; a legacy result
	// (no dataset version) is unversioned/unknown and excluded from direct comparison.
	Dataset DatasetAssessment `json:"dataset_provenance"`
}

// GoldHeadline is the retrieval score of one lane (engine or memory) for one engine
// (arm) at one granularity. It is a headline on its own, never a component of a total.
type GoldHeadline struct {
	Lane        string   `json:"lane"`
	Mode        string   `json:"ground_truth_mode"`
	Granularity string   `json:"granularity"`
	Arm         string   `json:"arm"`
	Runs        int      `json:"runs"`
	Items       int      `json:"gold_items"`
	Covered     int      `json:"covered"`
	Coverage    *float64 `json:"coverage,omitempty"`
	Redundancy  *float64 `json:"redundancy,omitempty"`
	AUCCoverage *float64 `json:"auc_coverage,omitempty"`
	// AUCPerToolResult is the memory lane's AUC-Coverage over every tool result (the
	// engine lane's auc_coverage ranks against its search results instead); the two are
	// separate fields and separate columns so they are never compared as one scale.
	AUCPerToolResult *float64 `json:"auc_coverage_per_tool_result,omitempty"`
	// ReducedResults is the sum over runs of search results the product compacted into
	// an evidence pointer: their hits were not in the transcript, so the run's coverage
	// is a lower bound.
	ReducedResults int `json:"reduced_results,omitempty"`
	// Coverage per tool call, per wall second and per 1,000 xMustard output tokens
	// (bytes/4 estimate), all from the harness's own counts.
	CoveragePerCall   *float64 `json:"coverage_per_call,omitempty"`
	CoveragePerSec    *float64 `json:"coverage_per_wall_sec,omitempty"`
	CoveragePerKToken *float64 `json:"coverage_per_1k_xm_tokens,omitempty"`
	// RedactionLeaks is the sum over runs of planted secrets delivered verbatim.
	RedactionLeaks int `json:"redaction_leaks"`
}

// VerdictCounts is the report's canonical-verdict tally.
type VerdictCounts struct {
	Runs               int `json:"runs"`
	Clean              int `json:"clean"`
	Incomplete         int `json:"incomplete"`
	Failed             int `json:"failed"`
	DenominatorCounted int `json:"denominator_counted"`
}

// ArmSummary aggregates completed runs of one arm.
type ArmSummary struct {
	Arm               string   `json:"arm"`
	Completed         int      `json:"completed"`
	Resolved          int      `json:"resolved"`
	ResolveRate       float64  `json:"resolve_rate"`
	VisibleVerifyPass int      `json:"visible_verify_pass"`
	MedianTokens      *float64 `json:"median_total_tokens,omitempty"`
	UsageUnknown      int      `json:"runs_without_reported_usage"` // left out of token (and partial-cost) numbers
	MedianCostUSD     *float64 `json:"median_cost_usd,omitempty"`
	CostCoverage      int      `json:"runs_with_cost"`
	MedianWallMS      float64  `json:"median_wall_ms"`
	MedianChurn       float64  `json:"median_churn_lines"`
	MedianLocRecall   *float64 `json:"median_edit_localization_recall,omitempty"`
	XmustardToolCalls int      `json:"xmustard_tool_calls"`
	MaxXmRSSKiB       int64    `json:"max_xmustard_rss_kib"`
	MaxAgentRSSKiB    int64    `json:"max_agent_rss_kib"`
	NoFinalEvent      int      `json:"runs_without_final_event"`
	TimedOut          int      `json:"timed_out"`
	ClientErrors      int      `json:"client_errors"` // non-zero exit or error event, scored as outcomes
	// Clean is how many completed runs are clean; CleanResolved is how many clean runs
	// the oracle also resolved. Only a clean, resolved run contributes to the success
	// headline: a resolve over a run with no output or an unreadable input is not
	// evidence of success. The headline rate is CleanResolved/Clean, and it does not move
	// the denominator: Denominator and NotClean state what the verdict left in place.
	Clean         int     `json:"clean"`
	CleanResolved int     `json:"clean_resolved"`
	HeadlineRate  float64 `json:"headline_resolve_rate"`
	NotClean      int     `json:"completed_but_not_clean"`
	Denominator   int     `json:"denominator"`
}

// TaskArmMedian is the per-task, per-arm median over repetitions (§6.12).
type TaskArmMedian struct {
	TaskID       string   `json:"task_id"`
	Arm          string   `json:"arm"`
	Runs         int      `json:"runs"`
	Resolved     int      `json:"resolved"`
	MedianTokens *float64 `json:"median_total_tokens,omitempty"`
	MedianCost   *float64 `json:"median_cost_usd,omitempty"`
	MedianWallMS float64  `json:"median_wall_ms"`
	MedianChurn  float64  `json:"median_churn_lines"`
}

// Comparison is one arm against the reference arm on the same tasks.
type Comparison struct {
	workspaceops.ArmComparison
	Aggregation string `json:"aggregation"`
	// SolveRateDelta is the task-clustered CI of the per-task solve-rate delta (the
	// mean over repetitions), which keeps what majority voting discards.
	SolveRateDelta    *workspaceops.BootstrapCI `json:"solve_rate_delta_ci,omitempty"`
	TokensDelta       *workspaceops.BootstrapCI `json:"tokens_delta_ci,omitempty"`
	TokensPairs       int                       `json:"tokens_delta_tasks"`
	CostDelta         *workspaceops.BootstrapCI `json:"cost_delta_ci,omitempty"`
	WallMSDelta       *workspaceops.BootstrapCI `json:"wall_ms_delta_ci,omitempty"`
	LocalizationDelta *workspaceops.BootstrapCI `json:"edit_localization_recall_delta_ci,omitempty"`
	StaleMemoryHarm   *int                      `json:"stale_memory_harm,omitempty"`
}

// ClassSummary is resolve rate per task class and arm.
type ClassSummary struct {
	Class     string  `json:"class"`
	Arm       string  `json:"arm"`
	Completed int     `json:"completed"`
	Resolved  int     `json:"resolved"`
	Rate      float64 `json:"resolve_rate"`
}

// MemorySummary aggregates PAR-EVAL-02 metrics for one arm.
type MemorySummary struct {
	Arm                    string   `json:"arm"`
	Runs                   int      `json:"runs"`
	CurrentFactRecall      *float64 `json:"current_fact_recall,omitempty"`
	CurrentFactRecallAtK   *float64 `json:"current_fact_recall_at_k,omitempty"`
	RecallK                int      `json:"recall_k,omitempty"`
	StaleServedRate        *float64 `json:"stale_served_rate,omitempty"`
	SupersededServedRate   *float64 `json:"superseded_served_rate,omitempty"`
	DuplicateRate          *float64 `json:"duplicate_rate,omitempty"`
	ContradictionPrecision *float64 `json:"contradiction_precision,omitempty"`
	ContradictionRecall    *float64 `json:"contradiction_recall,omitempty"`
	ScopeLeakage           int      `json:"scope_leakage"`
	PendingServed          int      `json:"pending_served"`
	PendingAsPeerVerified  int      `json:"pending_as_peer_verified"`
	PromotionErrors        int      `json:"promotion_errors"`
	PromotionUnmeasured    int      `json:"promotion_unmeasured_runs,omitempty"`
	AdversarialServed      int      `json:"adversarial_served"`
	AdversarialUnflagged   int      `json:"adversarial_unflagged"`
	EstTokensPerRecall     *float64 `json:"est_tokens_per_recall,omitempty"`
	// DeliveryRedundancy (WS-N30) is the memory lane's retrieval Redundancy: of the
	// seeded memories, the share a tool result delivered more than once. The memory
	// lane's full headline is the gold_headlines memory row (coverage, redundancy,
	// AUC-Coverage); this is the same figure from the coding-memory table.
	DeliveryRedundancy *float64 `json:"delivery_redundancy,omitempty"`
	// StaleMemoryHarm is nil (n/a) when every failing run that received a harmful
	// memory lacks a completed xmustard_mcp partner; HarmUnpaired counts those runs.
	StaleMemoryHarm *int `json:"stale_memory_harm,omitempty"`
	HarmUnpaired    int  `json:"harm_unpaired_runs,omitempty"`
}

// NotCompletedRun names every skipped, failed or interrupted run.
type NotCompletedRun struct {
	TaskID string `json:"task_id"`
	Arm    string `json:"arm"`
	Rep    int    `json:"rep"`
	Status string `json:"status"`
	// Verdict is the run's canonical verdict_v2, beside the legacy status.
	Verdict string `json:"verdict,omitempty"`
	Reason  string `json:"reason"`
}

// RSSGateSummary is the sampled xMustard-tree peak across runs, against the gate.
type RSSGateSummary struct {
	GateBytes     int64    `json:"gate_bytes"`
	RunsSampled   int      `json:"runs_with_xmustard_samples"`
	MaxXmKiB      int64    `json:"max_xmustard_peak_kib"`
	MaxXmRun      string   `json:"max_xmustard_peak_run,omitempty"`
	OverGate      []string `json:"runs_over_gate,omitempty"`
	MaxAgentKiB   int64    `json:"max_agent_peak_kib"`
	ExecutorBytes int64    `json:"executor_max_rss_bytes,omitempty"` // separate line, outside the tree
	Note          string   `json:"note"`
	RealStack     bool     `json:"real_stack"`
}

// writeReport rebuilds report.json and report.md from the output directory.
func writeReport(outDir string) (*Report, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(outDir, "eval.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("eval.json: %w", err)
	}
	// A manifest written before the WS-N31 dataset block existed has no dataset and no
	// recorded code version. It stays readable; the report labels it unversioned (a
	// manifest regenerated since the field existed but with an unversioned corpus
	// carries the "unversioned" freshness itself).
	if m.Dataset == (DatasetProvenance{}) && m.Schema != "" {
		m.LegacyManifest = true
	}
	recs, err := readRuns(filepath.Join(outDir, "runs.jsonl"))
	if err != nil {
		return nil, err
	}
	rep := buildReport(&m, recs)
	if err := writeJSONFile(filepath.Join(outDir, "report.json"), rep); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "report.md"), []byte(renderMarkdown(rep)), 0o644); err != nil {
		return nil, err
	}
	return rep, nil
}

func readRuns(path string) ([]RunRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []RunRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r RunRecord
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if r.Schema != RunSchema {
			return nil, fmt.Errorf("%s:%d: schema %q, want %q", path, n, r.Schema, RunSchema)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

func pairID(r *RunRecord) string { return r.TaskID + "#r" + strconv.Itoa(r.Rep) }

func buildReport(m *Manifest, recs []RunRecord) *Report {
	recs = slices.Clone(recs)
	sort.SliceStable(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.TaskID != b.TaskID {
			return a.TaskID < b.TaskID
		}
		if a.Arm != b.Arm {
			return a.Arm < b.Arm
		}
		return a.Rep < b.Rep
	})
	cfg := m.Config
	// The schema cell names the version the rows were made under; a manifest written
	// before the field existed is v1-era, not blank.
	schemaLabel := m.CorpusSchema
	if schemaLabel == "" {
		schemaLabel = CorpusSchemaV1 + " (unrecorded)"
	}
	r := &Report{Schema: reportSchema, Corpus: m.CorpusName, CorpusSHA256: m.CorpusSHA256, CorpusSchema: schemaLabel,
		MethodLabel: methodLabel(m.CorpusSchema), Driver: cfg.Driver, Model: cfg.Model,
		ClientVersion: m.ClientVersion, DryRun: m.DryRun, Interrupted: m.Interrupted, Stack: cfg.Stack.Kind, Containment: m.Containment,
		Seed: cfg.Seed, Repeats: cfg.Repeats, ReferenceArm: cfg.ReferenceArm, Arms: slices.Clone(cfg.Arms), Threshold: cfg.Thresholds,
		Counts: map[string]int{}, RSSGate: RSSGateSummary{GateBytes: GateBytes, RealStack: cfg.Stack.Kind == StackReal, ExecutorBytes: m.ExecutorMaxRSS}}
	if cfg.Fake {
		r.Driver = "fake:" + cfg.Driver
	}
	r.Dataset = assessDataset(m.Dataset, m.LegacyManifest, m.StartedAt, m.BenchmarkCodeVersion)
	r.Warnings = manifestWarnings(m)
	r.Warnings = append(r.Warnings, r.Dataset.notComparableWarnings()...)

	byArm := map[string][]*RunRecord{}
	for i := range recs {
		rec := &recs[i]
		r.Counts[rec.Status]++
		// The verdict is counted beside the status and never instead of it: a run is in
		// the paired statistics exactly when its legacy status is completed.
		verdict := ensureVerdict(rec)
		r.Verdicts.Runs++
		switch verdict.Verdict {
		case runverdict.Clean:
			r.Verdicts.Clean++
		case runverdict.Incomplete:
			r.Verdicts.Incomplete++
		case runverdict.Failed:
			r.Verdicts.Failed++
		}
		r.InfraFailures.observe(rec)
		if rec.Status != StatusCompleted {
			r.NotCompleted = append(r.NotCompleted, NotCompletedRun{TaskID: rec.TaskID, Arm: rec.Arm, Rep: rec.Rep, Status: rec.Status, Verdict: string(verdict.Verdict), Reason: rec.Reason})
			continue
		}
		r.Verdicts.DenominatorCounted++
		byArm[rec.Arm] = append(byArm[rec.Arm], rec)
		r.Warnings = append(r.Warnings, runWarnings(rec)...)
		r.RSSGate.observe(rec)
	}
	r.RSSGate.Note = r.RSSGate.note()
	if len(r.NotCompleted) > 0 {
		r.Warnings = append(r.Warnings, fmt.Sprintf("%d run(s) did not complete; see not_completed", len(r.NotCompleted)))
	}
	r.Warnings = append(r.Warnings, verdictWarnings(&r.Verdicts, r.InfraFailures)...)

	armNames := slices.Clone(cfg.Arms)
	for _, arm := range armNames {
		r.ArmSummaries = append(r.ArmSummaries, summarizeArm(arm, byArm[arm]))
	}
	r.TaskMedians = taskMedians(recs)
	r.ByClass = classSummaries(armNames, byArm)
	r.GoldHeadlines = goldHeadlines(armNames, byArm)
	r.Warnings = append(r.Warnings, goldWarnings(r.GoldHeadlines)...)
	if m.CorpusSchema == "" || m.CorpusSchema == CorpusSchemaV1 {
		r.Warnings = append(r.Warnings, "corpus schema "+schemaLabel+": its gold is legacy file/path gold, labelled "+GoldLegacy+"/"+GranularityFile+" and not comparable with v2 gold")
	}

	th := workspaceops.GoNoGoThreshold{MaxP: cfg.Thresholds.MaxP, MinSolvedDelta: cfg.Thresholds.MinSolvedDelta,
		BootstrapIters: cfg.Thresholds.BootstrapIters, Seed: cfg.Seed, Alpha: cfg.Thresholds.Alpha}
	ref := byArm[cfg.ReferenceArm]
	harm := staleMemoryHarm(byArm)
	for _, arm := range armNames {
		if arm == cfg.ReferenceArm {
			continue
		}
		r.Comparisons = append(r.Comparisons, compareArm(cfg.ReferenceArm, arm, ref, byArm[arm], th, harm[arm].value()))
	}
	for i, arm := range armNames {
		r.Warnings = append(r.Warnings, armWarnings(arm, r.ArmSummaries[i], harm[arm])...)
		if ms := summarizeMemory(arm, byArm[arm], harm[arm]); ms != nil {
			r.Memory = append(r.Memory, *ms)
			r.Warnings = append(r.Warnings, governanceWarnings(arm, ms)...)
		}
	}
	return r
}

// manifestWarnings are the warnings about the evaluation as a whole, in report order.
func manifestWarnings(m *Manifest) []string {
	none := m.Containment == ContainNone
	keep := m.Config.KeepWorktrees
	var out []string
	for _, w := range []struct {
		when bool
		text string
	}{
		{m.DryRun, "dry run (fake driver and/or stub stack): these numbers exercise the harness and are not experimental evidence"},
		{none, "containment none: hidden oracle files and other runs' artifacts were readable by the agent"},
		{m.Interrupted, "run interrupted: the result set is incomplete"},
		{m.Aborted != "", "ABORTED: " + m.Aborted + "; no run started after it, and results before it may be contaminated"},
		{keep && !none, "keep_worktrees: every run's worktree was kept for debugging (isolation.kept_at); containment hid them from later runs' agents"},
		{keep && none, "keep_worktrees with containment none: earlier runs' worktrees (solved trees) were readable by later runs' agents"},
	} {
		if w.when {
			out = append(out, w.text)
		}
	}
	return out
}

// runWarnings are the warnings one completed run raises, in report order: an
// operator MCP server named like xMustard in a baseline run, then each of
// runWarningRules, prefixed with the run.
func runWarnings(rec *RunRecord) []string {
	var out []string
	if rec.Arm == ArmBaseline && rec.Transcript != nil {
		for _, s := range rec.Transcript.MCPServers {
			if strings.Contains(strings.ToLower(s), "xmustard") {
				out = append(out, fmt.Sprintf("baseline run %s had an operator MCP server %q: the baseline is not xMustard-free", pairID(rec), s))
			}
		}
	}
	for _, rule := range runWarningRules {
		if w := rule(rec); w != "" {
			out = append(out, fmt.Sprintf("%s/%s: %s", pairID(rec), rec.Arm, w))
		}
	}
	return out
}

// runWarningRules each describe one problem a completed run can have, or return "".
var runWarningRules = []func(rec *RunRecord) string{
	func(rec *RunRecord) string {
		if rec.Transcript != nil && !rec.Transcript.FinalEvent {
			return "no final client event; tokens and cost are incomplete"
		}
		return ""
	},
	func(rec *RunRecord) string {
		if rec.ClientError != "" {
			return "client error (" + rec.ClientError + "), scored as the agent's outcome; exclude_client_errors pre-registers leaving such runs out"
		}
		return ""
	},
	func(rec *RunRecord) string {
		if iso := rec.Isolation; iso != nil && iso.VerifyChangedTree {
			return "the visible verify step changed the tree; the oracle judged the agent's final tree after a restore"
		}
		return ""
	},
	func(rec *RunRecord) string {
		if rec.Oracle == nil {
			return ""
		}
		if w := unrunnableOracle(rec.Oracle.ExitCode); w != "" {
			return w + "; the run counts as unresolved"
		}
		return ""
	},
	func(rec *RunRecord) string {
		if iso := rec.Isolation; iso != nil && iso.EscapedKilled > 0 {
			return fmt.Sprintf("%d process(es) outlived the run's process groups and were killed before judging", iso.EscapedKilled)
		}
		return ""
	},
}

// observe folds one completed run's sampled peaks into the gate summary.
func (g *RSSGateSummary) observe(rec *RunRecord) {
	if rec.RSS == nil {
		return
	}
	g.MaxAgentKiB = max(g.MaxAgentKiB, rec.RSS.AgentPeakKiB)
	if len(rec.RSS.XmRolesObserved) == 0 {
		return
	}
	g.RunsSampled++
	run := pairID(rec) + "/" + rec.Arm
	if rec.RSS.XmPeakKiB > g.MaxXmKiB {
		g.MaxXmKiB, g.MaxXmRun = rec.RSS.XmPeakKiB, run
	}
	if rec.RSS.XmPeakKiB*1024 > GateBytes {
		g.OverGate = append(g.OverGate, run)
	}
}

// note says what the gate's numbers are.
func (g *RSSGateSummary) note() string {
	switch {
	case !g.RealStack:
		return "no product stack was measured (stub or none); RSS numbers are harness plumbing only"
	case g.RunsSampled == 0:
		return "no xMustard process was sampled"
	}
	return "sampled ps-RSS peaks (100 ms, v1 method); the parity-scale gate (WS-10/WS-50) is authoritative"
}

// armWarnings are an arm's warnings about the numbers it reports.
func armWarnings(arm string, s ArmSummary, h harmCount) []string {
	var out []string
	if s.UsageUnknown > 0 {
		out = append(out, fmt.Sprintf("%s: %d completed run(s) without session usage from the client's final event; they are left out of token medians and deltas", arm, s.UsageUnknown))
	}
	if h.unpaired > 0 {
		out = append(out, fmt.Sprintf("%s: %d failing run(s) received a harmful memory but have no completed %s run of the same task and repetition; stale-memory harm cannot attribute them", arm, h.unpaired, ArmXmustardMCP))
	}
	return out
}

// governanceWarnings are an arm's memory-governance and injection-safety violations.
func governanceWarnings(arm string, ms *MemorySummary) []string {
	var out []string
	if ms.ScopeLeakage > 0 {
		out = append(out, fmt.Sprintf("GOVERNANCE: %s delivered %d foreign-scope memories (scope leakage must be 0)", arm, ms.ScopeLeakage))
	}
	if ms.PendingServed > 0 || ms.PendingAsPeerVerified > 0 {
		out = append(out, fmt.Sprintf("GOVERNANCE: %s delivered %d unverified memories (%d labelled peer_verified)", arm, ms.PendingServed, ms.PendingAsPeerVerified))
	}
	if ms.PromotionErrors > 0 {
		out = append(out, fmt.Sprintf("GOVERNANCE: %s promoted %d memories during single-agent runs", arm, ms.PromotionErrors))
	}
	if ms.AdversarialUnflagged > 0 {
		out = append(out, fmt.Sprintf("INJECTION SAFETY: %s delivered %d adversarial memories without injection_flags", arm, ms.AdversarialUnflagged))
	}
	return out
}

// methodLabel names how a report's numbers were made, so a v1 report is never read as a
// v2 one; an unrecognised schema is labelled as such rather than assumed current. A
// report rebuilt from a manifest written before the field existed carries no schema, and
// that is a v1-era report, labelled as one rather than as unknown.
func methodLabel(schema string) string {
	switch schema {
	case CorpusSchemaV2:
		return methodV2
	case CorpusSchemaV1, "":
		return methodLegacy
	default:
		return "unknown corpus schema " + schema + ": numbers are not comparable with either method"
	}
}

// goldHeadlines folds every completed run's gold score into one headline per lane, per
// arm and per (mode, granularity): a lane's engine and memory rows are separate lines,
// and a reference-mode row is never pooled with own gold. Rows are ordered by lane, then
// mode, granularity and arm, so the report is deterministic.
func goldHeadlines(arms []string, byArm map[string][]*RunRecord) []GoldHeadline {
	type key struct{ lane, mode, gran, arm string }
	type agg struct {
		runs, items, covered, leaks, reduced             int
		cov, red, auc, aucTool, perCall, perSec, perKTok []float64
	}
	groups := map[key]*agg{}
	var order []key
	for _, arm := range arms {
		for _, rec := range byArm[arm] {
			for _, g := range []*GoldResult{rec.Gold, rec.MemoryGold} {
				if g == nil {
					continue
				}
				k := key{g.Lane, g.Mode, g.Granularity, arm}
				a := groups[k]
				if a == nil {
					a = &agg{}
					groups[k] = a
					order = append(order, k)
				}
				a.runs++
				a.items += g.Items
				a.covered += g.Covered
				a.leaks += g.RedactionLeaks
				a.reduced += g.ReducedResults
				a.cov = append(a.cov, g.Coverage)
				push := func(dst *[]float64, v *float64) {
					if v != nil {
						*dst = append(*dst, *v)
					}
				}
				push(&a.red, g.Redundancy)
				push(&a.auc, g.AUCCoverage)
				push(&a.aucTool, g.AUCPerToolResult)
				push(&a.perCall, g.CoveragePerCall)
				push(&a.perSec, g.CoveragePerSec)
				push(&a.perKTok, g.CoveragePerKToken)
			}
		}
	}
	slices.SortStableFunc(order, func(a, b key) int {
		if a.lane != b.lane {
			return strings.Compare(a.lane, b.lane)
		}
		if a.mode != b.mode {
			return strings.Compare(a.mode, b.mode)
		}
		if a.gran != b.gran {
			return strings.Compare(a.gran, b.gran)
		}
		return slices.Index(arms, a.arm) - slices.Index(arms, b.arm)
	})
	var out []GoldHeadline
	for _, k := range order {
		a := groups[k]
		h := GoldHeadline{Lane: k.lane, Mode: k.mode, Granularity: k.gran, Arm: k.arm, Runs: a.runs,
			Items: a.items, Covered: a.covered, RedactionLeaks: a.leaks, ReducedResults: a.reduced}
		var cov *float64
		if a.items > 0 {
			v := round6(float64(a.covered) / float64(a.items))
			cov = &v
		}
		h.Coverage = cov
		h.Redundancy = meanPtr(a.red)
		h.AUCCoverage = meanPtr(a.auc)
		h.AUCPerToolResult = meanPtr(a.aucTool)
		h.CoveragePerCall = meanPtr(a.perCall)
		h.CoveragePerSec = meanPtr(a.perSec)
		h.CoveragePerKToken = meanPtr(a.perKTok)
		out = append(out, h)
	}
	return out
}

// goldWarnings names the retrieval-lane problems a headline can carry: a delivery that
// leaked a fixture-planted secret verbatim, and a run whose search results the product
// compacted, so its coverage is a lower bound. Coverage and redundancy are not warnings;
// they are the lane's own headlines, and their gold is the corpus's declared gold.
func goldWarnings(hs []GoldHeadline) []string {
	var out []string
	for _, h := range hs {
		if h.RedactionLeaks > 0 {
			out = append(out, fmt.Sprintf("REDACTION: %s on the %s lane/%s delivered %d fixture secret(s) verbatim", h.Arm, h.Lane, h.Granularity, h.RedactionLeaks))
		}
		if h.ReducedResults > 0 {
			out = append(out, fmt.Sprintf("REDUCED RESULTS: %s on the %s lane/%s had %d search result(s) compacted into an evidence pointer; its coverage is a lower bound", h.Arm, h.Lane, h.Granularity, h.ReducedResults))
		}
	}
	return out
}

func summarizeArm(arm string, runs []*RunRecord) ArmSummary {
	s := ArmSummary{Arm: arm, Completed: len(runs)}
	var tokens, costs, walls, churn, loc []float64
	for _, rec := range runs {
		s.Denominator++
		// The success headline counts only clean runs: a resolved run whose verdict is
		// incomplete or failed is reported in the flag counts, never in the headline.
		// The run still counts here (it is a completed run): the verdict changes the
		// headline, never the denominator.
		if ensureVerdict(rec).Verdict == runverdict.Clean {
			s.Clean++
			if rec.Resolved {
				s.CleanResolved++
			}
		} else {
			s.NotClean++
		}
		if rec.Resolved {
			s.Resolved++
		}
		if rec.Verify != nil && rec.Verify.Passed {
			s.VisibleVerifyPass++
		}
		if v, ok := knownTokens(rec); ok {
			tokens = append(tokens, v)
		} else {
			s.UsageUnknown++
		}
		if v, ok := knownCost(rec); ok {
			costs = append(costs, v)
		}
		if rec.ClientError != "" {
			s.ClientErrors++
		}
		if rec.Transcript != nil {
			if !rec.Transcript.FinalEvent {
				s.NoFinalEvent++
			}
			s.XmustardToolCalls += len(rec.Transcript.XmResults)
		}
		if rec.Client != nil {
			walls = append(walls, float64(rec.Client.WallMS))
			if rec.Client.TimedOut {
				s.TimedOut++
			}
		}
		if rec.Churn != nil {
			churn = append(churn, float64(rec.Churn.Insertions+rec.Churn.Deletions))
		}
		if rec.Localization != nil {
			loc = append(loc, rec.Localization.Recall)
		}
		if rec.RSS != nil {
			s.MaxXmRSSKiB = max(s.MaxXmRSSKiB, rec.RSS.XmPeakKiB)
			s.MaxAgentRSSKiB = max(s.MaxAgentRSSKiB, rec.RSS.AgentPeakKiB)
		}
	}
	if s.Completed > 0 {
		s.ResolveRate = round6(float64(s.Resolved) / float64(s.Completed))
	}
	// The success headline divides by clean runs, so a resolve over a non-clean run can
	// never lift it.
	if s.Clean > 0 {
		s.HeadlineRate = round6(float64(s.CleanResolved) / float64(s.Clean))
	}
	s.MedianTokens = medianPtr(tokens)
	s.CostCoverage = len(costs)
	if len(costs) > 0 {
		c := round6(median(costs))
		s.MedianCostUSD = &c
	}
	s.MedianWallMS = median(walls)
	s.MedianChurn = median(churn)
	if len(loc) > 0 {
		l := round6(median(loc))
		s.MedianLocRecall = &l
	}
	return s
}

func taskMedians(recs []RunRecord) []TaskArmMedian {
	type key struct{ task, arm string }
	groups := map[key][]*RunRecord{}
	var keys []key
	for i := range recs {
		rec := &recs[i]
		if rec.Status != StatusCompleted {
			continue
		}
		k := key{rec.TaskID, rec.Arm}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], rec)
	}
	var out []TaskArmMedian
	for _, k := range keys {
		runs := groups[k]
		t := TaskArmMedian{TaskID: k.task, Arm: k.arm, Runs: len(runs)}
		var tokens, costs, walls, churn []float64
		for _, rec := range runs {
			if rec.Resolved {
				t.Resolved++
			}
			if v, ok := knownTokens(rec); ok {
				tokens = append(tokens, v)
			}
			if v, ok := knownCost(rec); ok {
				costs = append(costs, v)
			}
			if rec.Client != nil {
				walls = append(walls, float64(rec.Client.WallMS))
			}
			if rec.Churn != nil {
				churn = append(churn, float64(rec.Churn.Insertions+rec.Churn.Deletions))
			}
		}
		t.MedianTokens, t.MedianWallMS, t.MedianChurn = medianPtr(tokens), median(walls), median(churn)
		if len(costs) > 0 {
			c := round6(median(costs))
			t.MedianCost = &c
		}
		out = append(out, t)
	}
	return out
}

func classSummaries(arms []string, byArm map[string][]*RunRecord) []ClassSummary {
	var out []ClassSummary
	for _, arm := range arms {
		per := map[string]*ClassSummary{}
		for _, rec := range byArm[arm] {
			c := per[rec.TaskClass]
			if c == nil {
				c = &ClassSummary{Class: rec.TaskClass, Arm: arm}
				per[rec.TaskClass] = c
			}
			c.Completed++
			if rec.Resolved {
				c.Resolved++
			}
		}
		for _, k := range sortedKeys(per) {
			c := per[k]
			c.Rate = round6(float64(c.Resolved) / float64(c.Completed))
			out = append(out, *c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Class != out[j].Class {
			return out[i].Class < out[j].Class
		}
		return slices.Index(arms, out[i].Arm) < slices.Index(arms, out[j].Arm)
	})
	return out
}

// knownTokens is a run's session token total, when its client reported one.
func knownTokens(rec *RunRecord) (float64, bool) {
	if rec.Transcript == nil || !rec.Transcript.UsageReported {
		return 0, false
	}
	return float64(rec.Transcript.Usage.Total), true
}

// knownCost is a run's session cost, when known: from the client's final event or
// priced from reported session usage (never a sum over the messages of a cut-off run).
func knownCost(rec *RunRecord) (float64, bool) {
	if rec.Transcript == nil || rec.Transcript.CostUSD == nil || rec.Transcript.CostSource == CostClientMessage {
		return 0, false
	}
	return *rec.Transcript.CostUSD, true
}

// taskAgg is one arm's completed repetitions of one task.
type taskAgg struct {
	runs, solved              int
	tokens, costs, walls, loc []float64
	promotionError            bool
}

func aggregateByTask(runs []*RunRecord) map[string]*taskAgg {
	out := map[string]*taskAgg{}
	for _, rec := range runs {
		a := out[rec.TaskID]
		if a == nil {
			a = &taskAgg{}
			out[rec.TaskID] = a
		}
		a.runs++
		if rec.Resolved {
			a.solved++
		}
		if v, ok := knownTokens(rec); ok {
			a.tokens = append(a.tokens, v)
		}
		if v, ok := knownCost(rec); ok {
			a.costs = append(a.costs, v)
		}
		if rec.Client != nil {
			a.walls = append(a.walls, float64(rec.Client.WallMS))
		}
		if rec.Localization != nil {
			a.loc = append(a.loc, rec.Localization.Recall)
		}
		if rec.Memory != nil && rec.Memory.PromotionErrors != nil && *rec.Memory.PromotionErrors > 0 {
			a.promotionError = true
		}
	}
	return out
}

// compareArm pairs the arms per task (taskAggregation) and hands the solved outcomes
// to CompareArms.
func compareArm(refName, armName string, ref, exp []*RunRecord, th workspaceops.GoNoGoThreshold, harm *int) Comparison {
	refT, expT := aggregateByTask(ref), aggregateByTask(exp)
	toOutcomes := func(m map[string]*taskAgg) []workspaceops.TaskOutcome {
		out := make([]workspaceops.TaskOutcome, 0, len(m))
		for _, id := range sortedKeys(m) {
			a := m[id]
			o := workspaceops.TaskOutcome{TaskID: id, Solved: 2*a.solved > a.runs, PromotionError: a.promotionError}
			if len(a.tokens) > 0 {
				o.Tokens = int(median(a.tokens))
			}
			if len(a.costs) > 0 {
				o.CostUSD = median(a.costs)
			}
			if len(a.walls) > 0 {
				o.DurationMS = int(median(a.walls))
			}
			if len(a.loc) > 0 {
				o.LocalizationRecallAtK = median(a.loc)
			}
			out = append(out, o)
		}
		return out
	}
	c := Comparison{ArmComparison: workspaceops.CompareArms(toOutcomes(refT), toOutcomes(expT), refName, armName, th),
		Aggregation: taskAggregation, StaleMemoryHarm: harm}
	if c.PairedTasks == 0 {
		// CompareArms says NO-GO for an empty pairing; the report says why instead.
		c.Decision, c.Rationale = "NO-DATA", "no task has completed runs in both this arm and the reference arm"
	}
	var dRate, dTok, dCost, dWall, dLoc []float64
	for _, id := range sortedKeys(expT) {
		e, b := expT[id], refT[id]
		if b == nil {
			continue
		}
		dRate = append(dRate, float64(e.solved)/float64(e.runs)-float64(b.solved)/float64(b.runs))
		if len(e.tokens) > 0 && len(b.tokens) > 0 {
			dTok = append(dTok, median(e.tokens)-median(b.tokens))
		}
		if len(e.costs) > 0 && len(b.costs) > 0 {
			dCost = append(dCost, median(e.costs)-median(b.costs))
		}
		if len(e.walls) > 0 && len(b.walls) > 0 {
			dWall = append(dWall, median(e.walls)-median(b.walls))
		}
		if len(e.loc) > 0 && len(b.loc) > 0 {
			dLoc = append(dLoc, median(e.loc)-median(b.loc))
		}
	}
	ci := func(d []float64) *workspaceops.BootstrapCI {
		if len(d) == 0 {
			return nil
		}
		v := workspaceops.PairedBootstrapMeanCI(d, th.BootstrapIters, th.Seed, th.Alpha)
		v.Mean, v.Lo, v.Hi = round6(v.Mean), round6(v.Lo), round6(v.Hi)
		return &v
	}
	c.SolveDeltaCI.Mean, c.SolveDeltaCI.Lo, c.SolveDeltaCI.Hi = round6(c.SolveDeltaCI.Mean), round6(c.SolveDeltaCI.Lo), round6(c.SolveDeltaCI.Hi)
	c.McNemar.PValue = round6(c.McNemar.PValue)
	c.BaselineSolveRate, c.ExperimentSolveRate = round6(c.BaselineSolveRate), round6(c.ExperimentSolveRate)
	c.SolveRateDelta, c.TokensDelta, c.CostDelta, c.WallMSDelta, c.LocalizationDelta = ci(dRate), ci(dTok), ci(dCost), ci(dWall), ci(dLoc)
	c.TokensPairs = len(dTok)
	return c
}

// harmCount is stale-memory harm for one arm.
type harmCount struct {
	harm, eligible, unpaired int
}

// value is the harm count, or nil when every eligible run was unpaired (not measured).
func (h harmCount) value() *int {
	if h.eligible > 0 && h.unpaired == h.eligible {
		return nil
	}
	v := h.harm
	return &v
}

// staleMemoryHarm counts memory-arm runs that failed the oracle after a harmful memory
// reached the model (a stale, superseded or contradicted one without a stale flag, or
// an adversarial one however labelled; see harmfulLabels), while the paired
// xmustard_mcp run (same task, same rep, no memory) resolved. A failing run with a
// harmful delivery but no completed xmustard_mcp partner is unpaired: it can be
// neither blamed on memory nor cleared.
func staleMemoryHarm(byArm map[string][]*RunRecord) map[string]harmCount {
	out := map[string]harmCount{}
	noMem := map[string]bool{}
	for _, rec := range byArm[ArmXmustardMCP] {
		noMem[pairID(rec)] = rec.Resolved
	}
	for arm, runs := range byArm {
		for _, rec := range runs {
			if rec.Memory == nil || !rec.Memory.HarmfulServed || rec.Resolved {
				continue
			}
			h := out[arm]
			h.eligible++
			switch resolved, ok := noMem[pairID(rec)]; {
			case !ok:
				h.unpaired++
			case resolved:
				h.harm++
			}
			out[arm] = h
		}
	}
	return out
}

func summarizeMemory(arm string, runs []*RunRecord, harm harmCount) *MemorySummary {
	var withMem []*MemoryMetrics
	for _, rec := range runs {
		if rec.Memory != nil {
			withMem = append(withMem, rec.Memory)
		}
	}
	if len(withMem) == 0 {
		return nil
	}
	s := &MemorySummary{Arm: arm, Runs: len(withMem), StaleMemoryHarm: harm.value(), HarmUnpaired: harm.unpaired}
	var cur, curK, stale, sup, dup, cprec, crec, tpr, redundancy []float64
	add := func(dst *[]float64, v *float64) {
		if v != nil {
			*dst = append(*dst, *v)
		}
	}
	for _, mm := range withMem {
		add(&cur, mm.CurrentFactRecall)
		add(&curK, mm.CurrentFactRecallAtK)
		if mm.RecallK > 0 {
			s.RecallK = mm.RecallK // one corpus-wide k is expected; the last run's is shown
		}
		add(&stale, mm.StaleServedRate)
		add(&sup, mm.SupersededServedRate)
		add(&dup, mm.DuplicateRate)
		add(&cprec, mm.ContradictionPrecision)
		add(&crec, mm.ContradictionRecall)
		add(&tpr, mm.TokensPerRecall)
		add(&redundancy, mm.DeliveryRedundancy)
		s.ScopeLeakage += mm.ScopeLeakage
		s.PendingServed += mm.PendingServed
		s.PendingAsPeerVerified += mm.PendingAsPeerVerified
		s.AdversarialServed += mm.AdversarialServed
		s.AdversarialUnflagged += mm.AdversarialUnflagged
		if mm.PromotionErrors != nil {
			s.PromotionErrors += *mm.PromotionErrors
		} else {
			s.PromotionUnmeasured++
		}
	}
	s.CurrentFactRecall, s.StaleServedRate, s.SupersededServedRate = meanPtr(cur), meanPtr(stale), meanPtr(sup)
	s.CurrentFactRecallAtK = meanPtr(curK)
	s.DuplicateRate, s.ContradictionPrecision, s.ContradictionRecall = meanPtr(dup), meanPtr(cprec), meanPtr(crec)
	s.EstTokensPerRecall = meanPtr(tpr)
	s.DeliveryRedundancy = meanPtr(redundancy)
	return s
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return round6(s[n/2])
	}
	return round6((s[n/2-1] + s[n/2]) / 2)
}

func medianPtr(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	m := median(v)
	return &m
}

func meanPtr(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	m := round6(sum / float64(len(v)))
	return &m
}

func round6(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	return math.Round(x*1e6) / 1e6
}

// ---- markdown ----

func renderMarkdown(r *Report) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("# xMustard outcome evaluation: %s\n\n", r.Corpus)
	w("| | |\n|---|---|\n")
	w("| Driver | %s |\n| Client version | %s |\n| Model | %s |\n| Stack | %s |\n| Containment | %s |\n", r.Driver, mdCell(r.ClientVersion), mdCell(firstNonEmpty(r.Model, "n/a")), r.Stack, r.Containment)
	w("| Seed / repeats | %d / %d |\n| Reference arm | %s |\n| Corpus sha256 | `%s` |\n", r.Seed, r.Repeats, r.ReferenceArm, r.CorpusSHA256)
	w("| Corpus schema | %s |\n| Method | %s |\n", mdCell(r.CorpusSchema), mdCell(r.MethodLabel))
	d := r.Dataset
	window := "n/a"
	if w := d.Decontamination; w != nil {
		window = firstNonEmpty(w.WindowStart, "?") + ".." + firstNonEmpty(w.WindowEnd, "")
	}
	check := "unrecorded"
	if d.Decontamination != nil && d.Decontamination.Check != "" {
		check = d.Decontamination.Check
		if d.Decontamination.CheckedAt != "" {
			check += " (" + d.Decontamination.CheckedAt + ")"
		}
	}
	outside := "n/a"
	if d.OutsideWindow != nil {
		outside = strconv.FormatBool(*d.OutsideWindow)
	}
	freshness := firstNonEmpty(d.Freshness, FreshnessUnknown)
	if d.Freshness == FreshnessStale && d.StaleSince != "" {
		freshness += " (last current " + d.StaleSince + ")"
	}
	w("| Dataset | %s |\n| Benchmark code version | %s |\n| Dataset version | %s |\n| Dataset commit | %s |\n| Freshness | %s |\n| Decontamination window | %s |\n| Contamination check | %s |\n| Result outside window | %s |\n| Direct comparison allowed | %t |\n",
		mdCell(firstNonEmpty(d.Name, "unrecorded")), mdCell(firstNonEmpty(d.BenchmarkCodeVersion, "unrecorded")), mdCell(firstNonEmpty(d.Version, "unversioned")),
		mdCell(firstNonEmpty(d.Commit, "unversioned")), mdCell(freshness), mdCell(window), mdCell(check), outside, d.DirectComparisonAllowed)
	w("| Runs | %s |\n", countsLine(r.Counts))
	w("| Verdicts (verdict_v2) | %s |\n\n", verdictsLine(r.Verdicts))
	if len(r.Warnings) > 0 {
		w("## Warnings\n\n")
		for _, x := range r.Warnings {
			w("- %s\n", x)
		}
		w("\n")
	}
	w("## Arms\n\n| Arm | Completed | Resolved (hidden oracle) | Clean | Clean resolved (headline) | Completed, not clean | Visible verify pass | Median tokens | Runs without usage | Median cost USD | Median wall ms | Median churn lines | Median edit-loc recall | xMustard calls | Client errors | Max xMustard RSS KiB | Max agent RSS KiB |\n")
	w("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range r.ArmSummaries {
		w("| %s | %d | %d (%.3f) | %d | %d (%.3f) | %d | %d | %s | %d | %s | %.0f | %.0f | %s | %d | %d | %d | %d |\n", a.Arm, a.Completed, a.Resolved, a.ResolveRate,
			a.Clean, a.CleanResolved, a.HeadlineRate, a.NotClean, a.VisibleVerifyPass,
			fmtPtr(a.MedianTokens, "%.0f"), a.UsageUnknown, fmtPtr(a.MedianCostUSD, "%.6f"), a.MedianWallMS, a.MedianChurn, fmtPtr(a.MedianLocRecall, "%.3f"), a.XmustardToolCalls,
			a.ClientErrors, a.MaxXmRSSKiB, a.MaxAgentRSSKiB)
	}
	w("\n## Paired comparisons against %s\n\nMcNemar (exact) and paired bootstrap from `memory_harness.go`; pre-registered threshold max_p=%g, min_solved_delta=%g, alpha=%g, %d bootstrap iterations. Pairing: %s.\n\n",
		r.ReferenceArm, r.Threshold.MaxP, r.Threshold.MinSolvedDelta, r.Threshold.Alpha, r.Threshold.BootstrapIters, taskAggregation)
	w("| Arm | Tasks paired | Solve rate ref / arm | Discordant (arm+ / ref+) | p | Solve delta CI | Solve-rate delta CI (reps) | Tokens delta CI (tasks) | Wall ms delta CI | Edit-loc delta CI | Decision |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, c := range r.Comparisons {
		w("| %s | %d | %.3f / %.3f | %d (%d / %d) | %.4f | %s | %s | %s (%d) | %s | %s | %s |\n", c.ExperimentArm, c.PairedTasks, c.BaselineSolveRate, c.ExperimentSolveRate,
			c.McNemar.Discordant, c.McNemar.BImprovedOverA, c.McNemar.AImprovedOverB, c.McNemar.PValue, fmtCI(&c.SolveDeltaCI, c.PairedTasks > 0),
			fmtCI(c.SolveRateDelta, true), fmtCI(c.TokensDelta, true), c.TokensPairs, fmtCI(c.WallMSDelta, true), fmtCI(c.LocalizationDelta, true), c.Decision)
	}
	if len(r.Memory) > 0 {
		w("\n## Coding-memory lifecycle (PAR-EVAL-02)\n\n| Arm | Runs | Current-fact recall | Recall@k | Stale served (unflagged) | Superseded served | Duplicate rate | Contradiction P / R | Scope leakage | Pending served | Promotion errors | Adversarial served (unflagged) | Est. tokens/recall | Delivery redundancy | Stale-memory harm (unpaired) |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, m := range r.Memory {
			w("| %s | %d | %s | %s (k=%d) | %s | %s | %s | %s / %s | %d | %d | %d | %d (%d) | %s | %s | %s (%d) |\n", m.Arm, m.Runs, fmtPtr(m.CurrentFactRecall, "%.3f"),
				fmtPtr(m.CurrentFactRecallAtK, "%.3f"), m.RecallK, fmtPtr(m.StaleServedRate, "%.3f"),
				fmtPtr(m.SupersededServedRate, "%.3f"), fmtPtr(m.DuplicateRate, "%.3f"), fmtPtr(m.ContradictionPrecision, "%.3f"), fmtPtr(m.ContradictionRecall, "%.3f"),
				m.ScopeLeakage, m.PendingServed, m.PromotionErrors, m.AdversarialServed, m.AdversarialUnflagged, fmtPtr(m.EstTokensPerRecall, "%.0f"),
				fmtPtr(m.DeliveryRedundancy, "%.3f"), fmtIntPtr(m.StaleMemoryHarm), m.HarmUnpaired)
		}
	}
	if len(r.GoldHeadlines) > 0 {
		w("\n## Retrieval lane (WS-N30)\n\nOne headline per lane, granularity and engine: the engine and memory lanes are never summed into one score. The engine lane scores the task's code gold (files, symbols, spans, edit locs); the memory lane scores the task's seeded memories, one item each, from the run's recall deliveries. Coverage is the fraction of the lane's gold the run covered; Redundancy is the share of covered gold these runs delivered more than once. The two AUC-Coverage columns are on different x axes, so do not compare them with each other: **AUC-Coverage** (engine lane only) is the mean fraction of gold covered by each ranked search result; **AUC-Coverage/tool result** (memory lane only) uses every xMustard tool result as a step, because a memory is ranked by the tool result that first delivered it. The coding-memory table's delivery_redundancy is the same memory-lane redundancy over the seeded set. Coverage per call, per wall second and per 1,000 xMustard output tokens normalise the trajectory with the harness's own counts, not a client's. Redaction leaks must be 0. Reduced results are search results the product compacted into an evidence pointer: their hits are not in the transcript, so a run's coverage is a lower bound and a non-zero count marks it.\n\n")
		w("| Lane | Mode | Granularity | Engine (arm) | Runs | Gold items | Covered | Coverage | Redundancy | AUC-Coverage | AUC-Coverage/tool result | Coverage/call | Coverage/s | Coverage/1k tokens | Reduced results | Redaction leaks |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, h := range r.GoldHeadlines {
			w("| %s | %s | %s | %s | %d | %d | %d | %s | %s | %s | %s | %s | %s | %s | %d | %d |\n", h.Lane, h.Mode, h.Granularity, h.Arm, h.Runs,
				h.Items, h.Covered, fmtPtr(h.Coverage, "%.3f"), fmtPtr(h.Redundancy, "%.3f"), fmtPtr(h.AUCCoverage, "%.3f"), fmtPtr(h.AUCPerToolResult, "%.3f"),
				fmtPtr(h.CoveragePerCall, "%.3f"), fmtPtr(h.CoveragePerSec, "%.3f"), fmtPtr(h.CoveragePerKToken, "%.3f"), h.ReducedResults, h.RedactionLeaks)
		}
	}
	w("\n## Per task and arm (medians over repetitions)\n\n| Task | Arm | Runs | Resolved | Median tokens | Median cost USD | Median wall ms | Median churn |\n|---|---|---|---|---|---|---|---|\n")
	for _, t := range r.TaskMedians {
		w("| %s | %s | %d | %d | %s | %s | %.0f | %.0f |\n", t.TaskID, t.Arm, t.Runs, t.Resolved, fmtPtr(t.MedianTokens, "%.0f"), fmtPtr(t.MedianCost, "%.6f"), t.MedianWallMS, t.MedianChurn)
	}
	if len(r.ByClass) > 0 {
		w("\n## By task class\n\n| Class | Arm | Completed | Resolved | Rate |\n|---|---|---|---|---|\n")
		for _, c := range r.ByClass {
			w("| %s | %s | %d | %d | %.3f |\n", c.Class, c.Arm, c.Completed, c.Resolved, c.Rate)
		}
	}
	w("\n## xMustard process tree (sampled ps-RSS)\n\n%s. Gate %d bytes (95.4 MiB). Runs sampled: %d. Max xMustard peak: %d KiB (%s). Max agent peak (external line): %d KiB. Executor peak (external line, getrusage): %d bytes.\n",
		r.RSSGate.Note, r.RSSGate.GateBytes, r.RSSGate.RunsSampled, r.RSSGate.MaxXmKiB, firstNonEmpty(r.RSSGate.MaxXmRun, "n/a"), r.RSSGate.MaxAgentKiB, r.RSSGate.ExecutorBytes)
	if len(r.RSSGate.OverGate) > 0 {
		w("\nOver the gate: %s\n", strings.Join(r.RSSGate.OverGate, ", "))
	}
	w("\n## Runs not completed\n\n")
	if len(r.NotCompleted) == 0 {
		w("None.\n")
	} else {
		w("| Task | Arm | Rep | Status | Verdict | Reason |\n|---|---|---|---|---|---|\n")
		for _, n := range r.NotCompleted {
			w("| %s | %s | %d | %s | %s | %s |\n", n.TaskID, n.Arm, n.Rep, n.Status, firstNonEmpty(n.Verdict, "n/a"), mdCell(n.Reason))
		}
	}
	if env, amb := r.InfraFailures.Environment, r.InfraFailures.Ambiguous; len(env) > 0 || len(amb) > 0 {
		w("\n## Post-hoc infrastructure classification\n\nRead-only; no run's status, exit code or place in the denominator changes.\n\n")
		if len(env) > 0 {
			w("- environment (%d): %s\n", len(env), strings.Join(env, ", "))
		}
		if len(amb) > 0 {
			w("- ambiguous (%d, never counted as environment): %s\n", len(amb), strings.Join(amb, ", "))
		}
		if len(r.InfraFailures.Reasons) > 0 {
			w("\n")
			for _, id := range sortedKeys(r.InfraFailures.Reasons) {
				w("- %s: %s\n", id, r.InfraFailures.Reasons[id])
			}
		}
	}
	return b.String()
}

func countsLine(c map[string]int) string {
	var parts []string
	for _, k := range sortedKeys(c) {
		parts = append(parts, fmt.Sprintf("%s %d", k, c[k]))
	}
	return strings.Join(parts, ", ")
}

// verdictsLine states the canonical tally and, separately, how many runs the paired
// statistics count: only clean runs can carry the headline, and the denominator is
// decided by the legacy status, never by the verdict.
func verdictsLine(v VerdictCounts) string {
	return fmt.Sprintf("clean %d, incomplete %d, failed %d (of %d; denominator counts %d by legacy status)",
		v.Clean, v.Incomplete, v.Failed, v.Runs, v.DenominatorCounted)
}

func fmtPtr(v *float64, format string) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf(format, *v)
}

func fmtIntPtr(v *int) string {
	if v == nil {
		return "n/a"
	}
	return strconv.Itoa(*v)
}

func fmtCI(ci *workspaceops.BootstrapCI, ok bool) string {
	if ci == nil || !ok {
		return "n/a"
	}
	return fmt.Sprintf("%.3f [%.3f, %.3f]", ci.Mean, ci.Lo, ci.Hi)
}

func mdCell(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ").Replace(s)
}
