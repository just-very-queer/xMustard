//! Execution flows (WS-38c; PAR-SYM-09): where execution starts and what it reaches.
//!
//! Two steps. First, **score the entry points**: a symbol that calls many things and is
//! called by few looks like the start of something, so the score is
//! `calleeCount / (callerCount + 1)`, doubled when the symbol is `exported`, times a
//! multiplier for how entry-point-like its name is. The top candidates become the seeds
//! of the second step, a **bounded DFS** over the resolved CALLS projection, which is
//! what PAR-SYM-09 requires: the lexical `structure` and `flow` layers are a different
//! graph about a different thing and are never walked here.
//!
//! Memory is the constraint that shapes both steps. The resolved CALLS adjacency is a CSR
//! in the segment, so one node's callees cost one `Vec<Edge>` and the graph is two `u32`
//! vectors. Everything else the answer needs is one `Vec` per admitted symbol: the row
//! for the name and path, the callee count and the caller count. Nothing proportional to
//! the repository's text is held, and nothing is read back on every step.
//!
//! Determinism is the other constraint. Seeds rank by score and break ties on the
//! symbol's own `(path, line, name)`, a total order over data the index already stores, so
//! two runs over one index agree byte-for-byte without a seed. Two seeds with the same
//! reachability set are one flow, so the answer's shape does not depend on the order the
//! seeds were visited in.

use std::collections::{BTreeMap, BTreeSet};
use std::rc::Rc;
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use sha2::Digest;

use super::csr::{self, Segment};
use super::impact::Direction;

/// Seeds scored at most (PAR-SYM-09's "top 200 candidates").
pub const MAX_CANDIDATES: usize = 200;
/// Steps deep a flow is walked (PAR-SYM-09).
pub const MAX_DEPTH: u32 = 10;
/// Callees explored per node (PAR-SYM-09's "branching 4").
pub const MAX_BRANCHING: usize = 4;
/// Steps a reachability set needs before it is a flow (PAR-SYM-09's "at least 3 steps").
pub const MIN_STEPS: usize = 3;
/// Flows one answer lists.
pub const MAX_FLOWS: usize = 200;
/// Steps listed per flow.
///
/// A listing bound, not a walk bound: the walk behind it can be much longer. `expanded_at`
/// lets a symbol be expanded once per distinct SHORTER depth, so the number of expansions is
/// not bounded by `MAX_DEPTH` and a wide tree reaches far past this cap — the root of a
/// 4-ary fixture walks 340 steps and lists 50 here
/// (`a_flow_lists_at_most_fifty_steps_and_counts_the_rest`). What the walk does NOT do is grow
/// with the repository: `MAX_CANDIDATES` bounds the seeds and each seed's walk is bounded by
/// the depth, branching and re-expansion rules, so the retained step list stays small. The
/// steps past this cap are counted in `truncated_step_lists` rather than dropped in silence.
pub const MAX_STEPS_LISTED: usize = 50;
/// Retained walked steps across EVERY seed's walk, summed, rather than per flow.
///
/// WS-38c-b decision r4-2. `MAX_FLOWS` and `MAX_STEPS_LISTED` both bound what the ANSWER
/// reports and are applied after the walks finish, so before this cap the retained set grew
/// with seeds x per-walk: at `MAX_CANDIDATES` seeds each holding a walk of up to
/// `MAX_STEPS_LISTED` steps, the sum was an addressable 10,000 while the reported caps read
/// 200 and 50. This cap is the sum, and it is the product of the two existing caps rather than
/// a new line: neither constant is raised, and a run that hits it reports `dropped_retained`
/// so the short answer is legible.
pub const MAX_RETAINED_STEPS: u64 = (MAX_CANDIDATES * MAX_STEPS_LISTED) as u64;
/// Steps that must share a name prefix before it is a flow's label.
pub const LABEL_MIN_MEMBERS: usize = 2;
/// The area of a symbol the community projection did not place: below the degree floor in
/// large-graph mode, or reachable only by edges under the confidence floor. It is a
/// sentinel rather than an area, so it is excluded from every flow's community count
/// instead of being reported as a community of its own.
pub const UNCLASSIFIED: u32 = u32::MAX;

/// How a flow's label was produced.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum LabelRule {
    /// The name prefix every listed step shares.
    NameStem,
    /// No shared prefix qualified, so the highest-scoring seed's own name.
    SeedName,
}

/// The label rules, in the order they are tried.
pub const LABEL_RULES: [&str; 2] = ["name_stem", "seed_name"];

/// Whether a flow stays inside one community or crosses into another.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum FlowClass {
    /// Every step sits in one community.
    Intra,
    /// The steps span two or more.
    Cross,
}

/// The classes, in the order the answer reports them.
pub const FLOW_CLASSES: [&str; 2] = ["intra", "cross"];

/// One row of the name-multiplier table: how entry-point-like a name looks. A table
/// rather than a ladder (§5.1 rule 10), published in the answer so a caller can read which
/// row scored which seed.
#[derive(Debug, Clone, Copy)]
pub struct NameRule {
    /// The published class name, and the answer's `name_classes[].name`.
    pub class: &'static str,
    /// The multiplier PAR-SYM-09's "times a name multiplier" applies.
    pub multiplier: f64,
    /// The prefix matched case-insensitively at the start of the name; `None` for the
    /// `main` row (matched exactly) and for the catch-all.
    pub prefix: Option<&'static str>,
}

/// The name-multiplier table, most specific first. `main` is matched exactly, because a
/// symbol that merely contains "main" is not a program entry point.
///
/// There is no `test` row (C-FLOWS). A test function is the start of a test run, not of
/// anything the program does, and doubling it made test drivers outrank the program's own
/// entry points. Symbols of test files are not seeds at all (`Node::test`); a `TestXxx` name
/// outside a test file is scored like any other name.
pub const NAME_RULES: &[NameRule] = &[
    NameRule {
        class: "main",
        multiplier: 2.0,
        prefix: None,
    },
    NameRule {
        class: "handler",
        multiplier: 1.5,
        prefix: Some("handle"),
    },
    NameRule {
        class: "command",
        multiplier: 1.5,
        prefix: Some("run"),
    },
    NameRule {
        class: "command",
        multiplier: 1.5,
        prefix: Some("start"),
    },
    NameRule {
        class: "command",
        multiplier: 1.5,
        prefix: Some("command"),
    },
    NameRule {
        class: "serve",
        multiplier: 1.25,
        prefix: Some("serve"),
    },
    NameRule {
        class: "plain",
        multiplier: 1.0,
        prefix: None,
    },
];

/// The multiplier of the class a name falls in.
pub fn name_multiplier(name: &str) -> f64 {
    class_of(name).multiplier
}

/// The name-multiplier row a name falls in: `main` exactly, then the first prefix row
/// that matches, then the catch-all. The catch-all is the table's last row and has no
/// prefix, so the fallback is only reached if the table is edited into a shape where no
/// row can match, which `class_of_is_total_over_the_table` guards.
fn class_of(name: &str) -> &'static NameRule {
    if name == "main" {
        return &NAME_RULES[0];
    }
    let lower = name.to_lowercase();
    for rule in NAME_RULES {
        if let Some(prefix) = rule.prefix
            && lower.starts_with(prefix)
        {
            return rule;
        }
    }
    NAME_RULES.last().expect("the table ends in a catch-all")
}

/// One symbol the walk may start from or reach.
struct Node {
    /// The index's node id for the symbol (`files + symbol id`).
    graph_node: u32,
    name: String,
    /// Shared by every node of one file: a 100k-symbol build otherwise allocated a path
    /// string per node, a third of its small allocations (C-FLOWS).
    path: Rc<str>,
    line: u32,
    /// Shared by every node of one kind, for the same reason.
    kind: Rc<str>,
    /// The symbol-granularity area this symbol belongs to, which is the partition the
    /// intra/cross classification reads.
    area: u32,
    /// PAR-SYM-09's exported doubling, read from the store rather than the segment.
    exported: bool,
    /// Test or fixture code by its stored class (`testkind`, impact's `is_test_node` rule:
    /// the declaration's own class, else its file's), so never an entry point: a test
    /// drives the program from outside, and its calls still count as callers.
    test: bool,
}

/// One scored entry-point candidate.
#[derive(Debug, Clone, Serialize)]
pub struct Seed {
    /// The index's node id for the symbol.
    pub node: u32,
    pub name: String,
    pub path: String,
    pub line: u32,
    pub kind: String,
    /// Distinct symbols that resolve a call to this one.
    pub callers: u64,
    /// Distinct symbols this one resolves a call to.
    pub callees: u64,
    /// `callees / (callers + 1)`, the base of the score.
    pub callees_ratio: f64,
    pub exported: bool,
    /// The name class whose multiplier applied.
    pub name_class: String,
    pub name_multiplier: f64,
    /// `callees_ratio × (2 if exported) × name_multiplier`.
    pub score: f64,
}

/// One step of a flow.
#[derive(Debug, Clone, Serialize)]
pub struct Step {
    pub node: u32,
    pub name: String,
    pub path: String,
    pub line: u32,
}

/// One flow: one reachability set, and every seed that reaches it.
#[derive(Debug, Clone, Serialize)]
pub struct Flow {
    pub label: String,
    pub label_rule: LabelRule,
    pub class: FlowClass,
    /// The seeds that reach exactly this set, best-scoring first.
    pub seeds: Vec<Seed>,
    /// The symbols the walk visited, seed first, capped at [`MAX_STEPS_LISTED`].
    pub steps: Vec<Step>,
    /// The steps the walk visited beyond the listed ones.
    pub steps_omitted: u64,
    /// The graph distance from a seed to the furthest visited step.
    pub depth: u32,
    /// Communities the visited steps span.
    pub communities: u64,
}

/// How many of each bound stopped something, so a short answer is never read as a
/// complete one. The flow index keeps it too ([`FlowIndex::truncation`]), so an impact
/// answer whose flows a bound shaped says so ([`Truncation::membership_bounds`]).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct Truncation {
    /// Callees the branching cap cut off.
    pub truncated_at_branching: u64,
    /// Callees the depth cap cut off.
    pub truncated_at_depth: u64,
    /// Candidates past [`MAX_CANDIDATES`], so never scored as seeds.
    pub dropped_candidates: u64,
    /// Seeds whose reachability set was shorter than [`MIN_STEPS`].
    pub dropped_under_min_steps: u64,
    /// Flows past [`MAX_FLOWS`].
    pub dropped_flows: u64,
    /// Visited steps past [`MAX_STEPS_LISTED`] across every flow.
    pub truncated_step_lists: u64,
    /// Steps the global retention cap kept out of the answer entirely (WS-38c-b r4-2).
    pub dropped_retained: u64,
}

impl Truncation {
    /// Whether any bound stopped anything.
    pub fn any(&self) -> bool {
        self.truncated_at_branching > 0
            || self.truncated_at_depth > 0
            || self.dropped_candidates > 0
            || self.dropped_under_min_steps > 0
            || self.dropped_flows > 0
            || self.truncated_step_lists > 0
            || self.dropped_retained > 0
    }

    /// The bounds that bit and can keep a symbol out of a flow it runs in, as the
    /// `flows_truncated:*` cause impact reports for each, with its count. A flow that was
    /// never built (a candidate past [`MAX_CANDIDATES`], a flow past [`MAX_FLOWS`], a walk
    /// the retention cap dropped) has no members at all, and a step past a walk's depth or
    /// branching cap or past [`MAX_STEPS_LISTED`] is not a member of the flow that reached
    /// it, so under any of these the flows a change touches are a lower bound. A seed whose
    /// reach is under [`MIN_STEPS`] is not among them: that is what a flow is, not a cap on
    /// which flows exist.
    pub fn membership_bounds(&self) -> impl Iterator<Item = (&'static str, u64)> + '_ {
        [
            ("flows_truncated:candidates", self.dropped_candidates),
            ("flows_truncated:flows", self.dropped_flows),
            ("flows_truncated:retained", self.dropped_retained),
            ("flows_truncated:depth", self.truncated_at_depth),
            ("flows_truncated:branching", self.truncated_at_branching),
            ("flows_truncated:step_lists", self.truncated_step_lists),
        ]
        .into_iter()
        .filter(|&(_, n)| n > 0)
    }
}

/// The answer of `index flows`.
#[derive(Debug, Clone, Serialize)]
pub struct Flows {
    pub command: &'static str,
    pub entry_points: Vec<Seed>,
    pub flows: Vec<Flow>,
    /// The deduplicated freshness envelope: every scored candidate, its callers and callees.
    /// Not serialized; dispatch uses it instead of reconstructing coverage from listed rows.
    ///
    /// WS-38c-b decision r4-4. A caller edge raises a symbol's `callers` count, which is the
    /// denominator of its score, so an unselected caller's file shaped every score the answer
    /// reports — but the selected seeds' files did not include it, so editing it could leave
    /// the answer claiming `current`. The candidate files are the widest honest input: a file
    /// with no edge to any scored candidate did not shape any score.
    #[serde(skip)]
    pub candidate_paths: Vec<String>,
    /// Admitted symbols: not local to a function body, in a file with a resolver.
    pub symbols_considered: u64,
    /// Admitted symbols the community projection did not place, so a reader can tell an
    /// `intra` flow whose steps were all classified from one that also had steps the
    /// partition declined to place. Excluded from every flow's `communities` count.
    pub unclassified_symbols: u64,
    /// Admitted symbols whose `exported` flag was true, so a caller can see how much of
    /// the index the ×2 doubling could reach.
    pub exported_symbols: u64,
    /// Scored candidates before [`MAX_CANDIDATES`], so the cap is legible.
    pub candidates: u64,
    /// Resolved CALLS edges the walks read.
    pub call_edges: u64,
    /// The bounds the run used, whether or not they bit.
    pub caps: Caps,
    /// Whether any bound stopped anything: the one-line reading of [`Truncation`], so a
    /// caller that only needs to know whether the answer is complete does not have to read
    /// six counters.
    pub truncated: bool,
    pub truncation: Truncation,
    /// The name-multiplier table, one row per class.
    pub name_classes: Vec<NameClass>,
}

/// The bounds a run used.
#[derive(Debug, Clone, Copy, Serialize)]
pub struct Caps {
    pub max_candidates: usize,
    pub max_depth: u32,
    pub max_branching: usize,
    pub min_steps: usize,
    pub max_flows: usize,
    pub max_steps_listed: usize,
    /// The global retention cap, so a caller can see the bound the answer's retained set
    /// answers under rather than having to multiply two published caps to find it.
    pub max_retained_steps: u64,
}

/// One published row of the name-multiplier table.
#[derive(Debug, Clone, Serialize)]
pub struct NameClass {
    pub name: String,
    /// The prefix the class matches, empty for the exact and catch-all rows.
    pub prefix: String,
    pub multiplier: f64,
}

/// Every limit of one run, so a caller can bound a run and a test can reach a cap the
/// fixture cannot afford to build.
#[derive(Debug, Clone, Copy)]
pub struct Limits {
    pub max_candidates: usize,
    pub max_flows: usize,
    pub max_steps_listed: usize,
    /// The global retention cap, summed across every walk (WS-38c-b r4-2).
    pub max_retained_steps: u64,
    pub max_depth: u32,
    pub max_branching: usize,
    pub min_steps: usize,
}

impl Default for Limits {
    fn default() -> Self {
        Self {
            max_candidates: MAX_CANDIDATES,
            max_flows: MAX_FLOWS,
            max_steps_listed: MAX_STEPS_LISTED,
            max_retained_steps: MAX_RETAINED_STEPS,
            max_depth: MAX_DEPTH,
            max_branching: MAX_BRANCHING,
            min_steps: MIN_STEPS,
        }
    }
}

// ---------------------------------------------------------------------------
// The build budget (C-FLOWS)
// ---------------------------------------------------------------------------

/// Visits one flows build may make before it gives up (C-FLOWS). A deterministic count:
/// symbols read back from the store, the areas projection's a-priori pass bound
/// ([`areas_cost`]), each admitted symbol and edge read into the call graph, and each walk
/// expansion and callee scanned. An index inside the default envelope costs a few million:
/// the resident test's 100k-symbol store with two resolved calls per symbol (200k CALLS,
/// 500k edges in all) spends 3,437,831, 17% of this, and the same store at three
/// (`MAX_PROJECTED_RECORDS`, the densest graph the build takes on) 17,664,879, most of it
/// in the walks. Real repositories spend far less: pi-mono (49,746 symbols, 113,471 edges)
/// 532,523 and cline (51,274 symbols, 118,743 edges) 557,686 (release, Linux build box,
/// 2026-12-16; the areas charge reads each admitted symbol's records once and charges each
/// propagation pass the projection's pairs only, [`super::areas::ProjectionBound`]). The
/// cap bites only on a graph past the envelope rather than on a large repository that
/// fits it.
pub const FLOW_BUILD_STEPS: u64 = 20_000_000;

/// The resolved call graph one flows build takes on: at most this many records for the
/// areas projection ([`super::areas::projected_records`]), read before the projection runs.
/// The step budget bounds the build's work, not its memory: the projection and the call
/// graph are allocated before the walks spend most of the steps, and they grow with the
/// resolved calls. The index envelope caps the symbols (100k), so this caps the rest, and
/// the heavy slot's declaration for the build (api-go `heavyFlowsBytes`, 36 MiB) holds at
/// any density it admits. Measured on the Linux build box (release, 2026-12-15) on the
/// 100k-symbol synthetic store (three runs each): two resolved calls per symbol peak at
/// 32.2-32.6 MiB RSS (21.6 MiB dirty), three (300k records, this bound) at 34.0-34.3 MiB
/// (23.5 MiB dirty); five went to 38.6 MiB before the step budget ran out (46.4 MiB before
/// the projection merged its records flat), and are now refused at the start, at 12.7 MiB.
pub const MAX_PROJECTED_RECORDS: u64 = 300_000;

/// The wall-clock safety net over [`FLOW_BUILD_STEPS`]: a machine slow enough to spend this
/// long inside the step budget gives up rather than holding the heavy slot it was admitted
/// to.
pub const FLOW_BUILD_TIME: Duration = Duration::from_secs(5);

/// What one flows build may spend.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BuildBudget {
    pub steps: u64,
    /// None: no wall-clock net (the `index flows` command).
    pub time: Option<Duration>,
}

impl BuildBudget {
    /// The budget `index flow-index` builds a [`FlowIndex`] under.
    pub const DEFAULT: BuildBudget = BuildBudget {
        steps: FLOW_BUILD_STEPS,
        time: Some(FLOW_BUILD_TIME),
    };

    /// No bound: the `index flows` command answers whatever the repository costs.
    pub fn unlimited() -> BuildBudget {
        BuildBudget {
            steps: u64::MAX,
            time: None,
        }
    }
}

impl Default for BuildBudget {
    fn default() -> Self {
        BuildBudget::DEFAULT
    }
}

/// Why a flows build gave no answer. Each bound reports its own cause, so a reader can tell
/// a graph too large for the step budget (deterministic: it fails again on the same index)
/// from a machine too slow for the time net (it may not).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Unavailable {
    /// [`BuildBudget::steps`] ran out.
    Steps,
    /// [`BuildBudget::time`] ran out.
    Time,
    /// The resolved call graph is larger than [`MAX_PROJECTED_RECORDS`], so the build was
    /// refused before it allocated the projection.
    Size,
    /// The build failed in a way that fails again on the same segment: the store's rows
    /// disagree with the segment it was built from, or the answer numbers more flows or
    /// steps than the index can. A read that failed (I/O, a busy or unreadable store) is
    /// not this: it may succeed on the next try, so it is [`FlowError::Failed`], and no
    /// outcome is stored for it.
    Failed(String),
    /// This generation's index is not stored yet: `index flow-index` has not built it, or
    /// is building it now. Not cached: the first call after the build is stored reads it.
    Pending,
}

/// The answer a caller gets while its generation's index is not stored yet (C-FLOWS): no
/// query builds it, so none waits on a build.
pub static PENDING: Unavailable = Unavailable::Pending;

impl Unavailable {
    /// The impact envelope's cause.
    pub fn cause(&self) -> &'static str {
        match self {
            Unavailable::Steps => "flows_unavailable:steps",
            Unavailable::Time => "flows_unavailable:time",
            Unavailable::Size => "flows_unavailable:size",
            Unavailable::Failed(_) => "flows_unavailable:error",
            Unavailable::Pending => "flows_unavailable:pending",
        }
    }
}

/// A flows build's error: an outcome that holds for the segment ([`Unavailable`]: a bound,
/// or a failure that repeats on it), or a read that failed underneath it and may not fail
/// again (`Failed`: a segment or store read, I/O, a busy store), which is never stored.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FlowError {
    Unavailable(Unavailable),
    Failed(String),
}

impl From<String> for FlowError {
    fn from(e: String) -> Self {
        FlowError::Failed(e)
    }
}

impl From<Unavailable> for FlowError {
    fn from(u: Unavailable) -> Self {
        FlowError::Unavailable(u)
    }
}

impl From<FlowError> for Unavailable {
    fn from(e: FlowError) -> Self {
        match e {
            FlowError::Unavailable(u) => u,
            FlowError::Failed(e) => Unavailable::Failed(e),
        }
    }
}

/// The running count against a [`BuildBudget`].
pub struct Meter {
    left: u64,
    used: u64,
    deadline: Option<Instant>,
    charges: u32,
}

impl Meter {
    pub fn new(budget: BuildBudget) -> Meter {
        Meter {
            left: budget.steps,
            used: 0,
            deadline: budget.time.and_then(|t| Instant::now().checked_add(t)),
            charges: 0,
        }
    }

    /// Spend `n` steps. The step bound is checked on every charge; the clock every 1024
    /// charges, so the net costs one clock read per thousand expansions.
    pub fn charge(&mut self, n: u64) -> Result<(), Unavailable> {
        if n > self.left {
            self.left = 0;
            return Err(Unavailable::Steps);
        }
        self.left -= n;
        self.used += n;
        self.charges = self.charges.wrapping_add(1);
        if self.charges.is_multiple_of(1024) {
            self.check_time()?;
        }
        Ok(())
    }

    /// The wall-clock net, checked now.
    pub fn check_time(&self) -> Result<(), Unavailable> {
        match self.deadline {
            Some(d) if Instant::now() >= d => Err(Unavailable::Time),
            _ => Ok(()),
        }
    }

    /// Steps spent so far.
    pub fn used(&self) -> u64 {
        self.used
    }
}

// ---------------------------------------------------------------------------
// The flow index impact reads (C-FLOWS)
// ---------------------------------------------------------------------------

/// The entry point a flow is listed under: its best-scoring seed.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct FlowEntry {
    pub name: String,
    pub path: String,
    pub line: u32,
}

/// One flow, as impact names it.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct FlowHeader {
    /// The flow's position in the `index flows` answer of the same generation.
    pub id: u32,
    pub label: String,
    pub class: FlowClass,
    pub entry: FlowEntry,
}

/// One symbol's place in one flow: position 0 is an entry (a seed of the flow), 1 and up
/// its listed steps in walk order.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct Member {
    pub node: u32,
    pub flow: u16,
    pub position: u16,
}

/// Rows of membership at most: every listed step of every retained walk plus every seed,
/// 10,000 + 200 = 10,200. The plan's "about 10k rows" is the step half of this: the listed
/// steps are capped by [`MAX_RETAINED_STEPS`] (the `index flows` answer's own global cap,
/// which this index must not cut below, or a step the answer lists would not be a member),
/// and each of the at most [`MAX_CANDIDATES`] seeds is a row at position 0 on top. At eight
/// bytes a row the cap is 81.6 KB.
pub const MAX_INDEX_MEMBERS: usize = MAX_RETAINED_STEPS as usize + MAX_CANDIDATES;

/// The flows of one generation, kept small enough to hold beside the snapshot: at most
/// [`MAX_FLOWS`] headers and [`MAX_INDEX_MEMBERS`] membership rows of eight bytes, sorted by
/// node, so "which flows run this symbol" is a binary search. Built once per generation from
/// the full answer, which is dropped once this is taken from it.
///
/// Membership is each flow's LISTED steps ([`MAX_STEPS_LISTED`] per flow) and its seeds, so
/// a symbol a walk reaches only past the listing cap is not a member: the flows a change
/// touches are a lower bound, like the walk caps that shape them.
#[derive(Debug, Clone)]
pub struct FlowIndex {
    headers: Vec<FlowHeader>,
    members: Vec<Member>,
    /// Steps the build spent against its budget.
    pub build_steps: u64,
    /// The bounds the build's answer ran into: kept with the index, so a reader can tell
    /// an index a cap shaped from a complete one.
    pub truncation: Truncation,
}

impl FlowIndex {
    /// The index of a finished answer. A flow id or listed position past `u16` (an
    /// answer built under limits far past [`MAX_FLOWS`] and [`MAX_STEPS_LISTED`]) is a
    /// failed build, not a silently shorter index.
    pub fn of(flows: &Flows, build_steps: u64) -> Result<FlowIndex, Unavailable> {
        let too_many = |what: &str| {
            Unavailable::Failed(format!(
                "flows: more {what} than the index can number (65,535)"
            ))
        };
        let mut headers = Vec::with_capacity(flows.flows.len());
        let mut members = Vec::new();
        for (id, flow) in flows.flows.iter().enumerate() {
            let fid = u16::try_from(id).map_err(|_| too_many("flows"))?;
            let entry = flow.seeds.first();
            headers.push(FlowHeader {
                id: id as u32,
                label: flow.label.clone(),
                class: flow.class,
                entry: FlowEntry {
                    name: entry.map(|s| s.name.clone()).unwrap_or_default(),
                    path: entry.map(|s| s.path.clone()).unwrap_or_default(),
                    line: entry.map_or(0, |s| s.line),
                },
            });
            for seed in &flow.seeds {
                members.push(Member {
                    node: seed.node,
                    flow: fid,
                    position: 0,
                });
            }
            for (k, step) in flow.steps.iter().enumerate() {
                members.push(Member {
                    node: step.node,
                    flow: fid,
                    position: u16::try_from(k + 1).map_err(|_| too_many("steps in a flow"))?,
                });
            }
        }
        // One row per (node, flow), at its earliest position.
        members.sort_unstable();
        members.dedup_by(|b, a| a.node == b.node && a.flow == b.flow);
        members.shrink_to_fit();
        headers.shrink_to_fit();
        Ok(FlowIndex {
            headers,
            members,
            build_steps,
            truncation: flows.truncation,
        })
    }

    /// Build the index of `snapshot` under `budget`, in this process. The full answer, the
    /// call graph and the areas projection are transient: only the returned index outlives
    /// the call. `index flow-index` runs it (one-shot, inside the supervisor's heavy slot)
    /// and stores the outcome for every reader of the segment ([`Stored`]).
    ///
    /// Err([`FlowError::Unavailable`]) is the segment's outcome, stored for every reader of
    /// the generation; Err([`FlowError::Failed`]) is a read that failed and may succeed on
    /// the next try, so its caller stores nothing ([`Stored::of`] refuses it).
    pub fn build(
        snapshot: &super::reader::Snapshot,
        budget: BuildBudget,
    ) -> Result<FlowIndex, FlowError> {
        // The projection and the call graph grow with the resolved calls. A graph too dense
        // for the build's memory line is refused before either is allocated, so it costs
        // one read of the records. `index flows` (no budget) is not bounded this way.
        let seg = &snapshot.seg;
        let records = super::areas::projected_records(seg, snapshot.resolved_files())?;
        if records > MAX_PROJECTED_RECORDS {
            return Err(Unavailable::Size.into());
        }
        let mut meter = Meter::new(budget);
        let flows = flows_metered(snapshot, Limits::default(), &mut meter)?;
        Ok(FlowIndex::of(&flows, meter.used())?)
    }

    /// An index of given rows, for a test that needs a shape no fixture builds.
    #[cfg(test)]
    pub(crate) fn from_parts(headers: Vec<FlowHeader>, mut members: Vec<Member>) -> FlowIndex {
        members.sort_unstable();
        FlowIndex {
            headers,
            members,
            build_steps: 0,
            truncation: Truncation::default(),
        }
    }

    /// Every flow, in `index flows` order.
    pub fn headers(&self) -> &[FlowHeader] {
        &self.headers
    }

    /// One flow's header.
    pub fn header(&self, flow: u16) -> Option<&FlowHeader> {
        self.headers.get(flow as usize)
    }

    /// The flows `node` is a member of, by flow id.
    pub fn of_node(&self, node: u32) -> &[Member] {
        let start = self.members.partition_point(|m| m.node < node);
        let end = self.members.partition_point(|m| m.node <= node);
        &self.members[start..end]
    }

    /// Membership rows held.
    pub fn member_count(&self) -> usize {
        self.members.len()
    }
}

// ---------------------------------------------------------------------------
// The stored flow index: built one-shot under the supervisor's heavy slot, read back by
// every query of the same graph segment (C-FLOWS)
// ---------------------------------------------------------------------------
//
// A flows build reads the whole call graph and runs the areas propagation over it: a
// whole-repository pass in the class of `index update`. So no query runs it. Measured in
// the resident service, its transient stays dirty in a single-arena heap after it is freed
// (+30 MiB after one build at 100k symbols and two resolved calls each, +55 MiB at the swap
// that builds the next, against PAR-IMP-02's 12 MiB line), and in a one-shot query it would
// be paid again by every call. Instead `index flow-index` builds the index of the store's
// current graph segment in its own process, which the supervisor starts inside its heavy
// slot (declared at that process's measured peak), and stores it beside the segment. Every
// reader of that segment, resident or one-shot, reads the stored index (tens of KB) and
// never builds: until it is stored, a query answers [`Unavailable::Pending`], and the
// supervisor, seeing that cause, starts the build.

/// The stored index's file name suffix: `<graph segment><STORED_SUFFIX>` beside the segment
/// it was built from. A segment's name carries its generation and a per-write nonce, so the
/// file names one segment exactly, and it is swept with that segment.
pub const STORED_SUFFIX: &str = ".flows";

/// The stored index's format. A file of another format is not read: the next build
/// replaces it. 2: the build's [`Truncation`] is stored with the index, so a file without
/// it (format 1) is not read as an index no bound shaped. 3: a failed build is stored as
/// `error` and a graph past [`MAX_PROJECTED_RECORDS`] as `size` (a format-2 reader would
/// refuse both and build again), and the entry-point filter reads each symbol's stored
/// `testkind` class instead of its file's test flag. 4: only a failure that repeats on
/// the segment is stored as `error` (a format-3 file may hold a failed read, latched), and
/// the step charge of the areas pass reads lexical records once, so a format-3 `steps`
/// outcome may be one this build admits.
///
/// A stored file is read whenever this and the package version match, and a segment is
/// not rewritten when only the core changes, so this is also the flows build's revision:
/// bump it with any change to what the build produces (`NAME_RULES`, the entry-point
/// filter, [`Limits`], the label or class rules, the membership layout), as an extractor
/// change bumps `EXTRACTOR_REVISION`, or a rebuilt core of the same version keeps reading
/// the old build's flows for the segment's lifetime.
pub const STORED_FORMAT: u32 = 4;

/// The largest stored file read back. [`MAX_INDEX_MEMBERS`] rows and [`MAX_FLOWS`] headers
/// are well under 1 MiB of JSON; a larger file is not one this binary wrote.
const STORED_MAX_BYTES: u64 = 4 << 20;

/// Where the flow index of graph segment `segment` in store directory `dir` is stored.
pub fn stored_path(dir: &std::path::Path, segment: &str) -> std::path::PathBuf {
    dir.join(format!("{segment}{STORED_SUFFIX}"))
}

/// The stored outcome of one graph segment's flows build: the index, the bound the build
/// ran into, or a failure that repeats on the segment ([`Unavailable::Failed`]: the store's
/// rows disagree with the segment, or the answer numbers more than the index can). Such an
/// outcome is kept for the segment's life, so readers answer `flows_unavailable:error`
/// rather than `pending` for a build that would never finish. A read that failed
/// ([`FlowError::Failed`]) has no stored form: `index flow-index` exits non-zero, the
/// supervisor does not ask again within the generation, and a restarted supervisor does.
#[derive(Debug, Serialize, Deserialize)]
#[non_exhaustive]
pub struct Stored {
    pub format: u32,
    /// The version of the binary that built it: another version's flows may differ, so its
    /// file is not read.
    pub version: String,
    /// The graph segment the index was built from, and its generation.
    pub segment: String,
    pub generation: i64,
    #[serde(default)]
    pub build_steps: u64,
    #[serde(default)]
    pub headers: Vec<FlowHeader>,
    /// Membership as flat `(node, flow, position)` triples, in index order.
    #[serde(default)]
    pub members: Vec<u32>,
    /// The bounds the build ran into ([`FlowIndex::truncation`]).
    #[serde(default)]
    pub truncation: Truncation,
    /// `steps`, `time` or `size` when a bound refused the build, `error` when it failed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unavailable: Option<String>,
    /// The failure, when `unavailable` is `error`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

impl Stored {
    /// The stored form of `built`, the outcome of a build of `segment` at `generation`.
    /// [`Unavailable::Pending`] has none: it is the answer while no build has run. Nor has a
    /// read that failed ([`FlowError::Failed`]): it may not fail again, so storing it would
    /// deny the whole generation its flows for one failed read.
    pub fn of(
        segment: &str,
        generation: i64,
        built: Result<FlowIndex, FlowError>,
    ) -> Result<Stored, String> {
        let mut stored = Stored {
            format: STORED_FORMAT,
            version: env!("CARGO_PKG_VERSION").to_string(),
            segment: segment.to_string(),
            generation,
            build_steps: 0,
            headers: Vec::new(),
            members: Vec::new(),
            truncation: Truncation::default(),
            unavailable: None,
            error: None,
        };
        let built = match built {
            Err(FlowError::Failed(e)) => {
                return Err(format!(
                    "flows build of {segment}: {e} (not stored: the read may succeed on the next \
                     try)"
                ));
            }
            Err(FlowError::Unavailable(u)) => Err(u),
            Ok(index) => Ok(index),
        };
        match built {
            Ok(index) => {
                stored.build_steps = index.build_steps;
                stored.truncation = index.truncation;
                stored.members = index
                    .members
                    .iter()
                    .flat_map(|m| [m.node, u32::from(m.flow), u32::from(m.position)])
                    .collect();
                stored.headers = index.headers;
            }
            Err(Unavailable::Steps) => stored.unavailable = Some("steps".into()),
            Err(Unavailable::Time) => stored.unavailable = Some("time".into()),
            Err(Unavailable::Size) => stored.unavailable = Some("size".into()),
            Err(Unavailable::Pending) => return Err("flows: no build ran".into()),
            Err(Unavailable::Failed(e)) => {
                stored.unavailable = Some("error".into());
                stored.error = Some(e);
            }
        }
        Ok(stored)
    }

    /// The outcome stored for `segment` at `generation`, checked. Err says why the file is
    /// not usable (another segment, generation, format or version, or malformed rows); a
    /// reader treats that as not built yet, and the next build replaces the file.
    pub fn into_outcome(
        self,
        segment: &str,
        generation: i64,
    ) -> Result<Result<FlowIndex, Unavailable>, String> {
        if self.format != STORED_FORMAT || self.version != env!("CARGO_PKG_VERSION") {
            return Err(format!(
                "flows: stored by format {} of version {}, not this binary's",
                self.format, self.version
            ));
        }
        if self.segment != segment || self.generation != generation {
            return Err(format!(
                "flows: stored for segment {} (generation {}), not {segment} ({generation})",
                self.segment, self.generation
            ));
        }
        match self.unavailable.as_deref() {
            None => {}
            Some("steps") => return Ok(Err(Unavailable::Steps)),
            Some("time") => return Ok(Err(Unavailable::Time)),
            Some("size") => return Ok(Err(Unavailable::Size)),
            Some("error") => {
                return Ok(Err(Unavailable::Failed(
                    self.error
                        .unwrap_or_else(|| "flows: the build failed".into()),
                )));
            }
            Some(other) => return Err(format!("flows: stored outcome {other}")),
        }
        if !self.members.len().is_multiple_of(3) || self.members.len() / 3 > MAX_INDEX_MEMBERS {
            return Err("flows: malformed membership".into());
        }
        if self.headers.len() > MAX_FLOWS {
            return Err("flows: more flows than a build lists".into());
        }
        let mut members = Vec::with_capacity(self.members.len() / 3);
        for row in self.members.as_chunks::<3>().0 {
            let (Ok(flow), Ok(position)) = (u16::try_from(row[1]), u16::try_from(row[2])) else {
                return Err("flows: malformed membership".into());
            };
            if usize::from(flow) >= self.headers.len() {
                return Err("flows: a member names no flow".into());
            }
            members.push(Member {
                node: row[0],
                flow,
                position,
            });
        }
        if !members.is_sorted() {
            return Err("flows: membership out of order".into());
        }
        let mut headers = self.headers;
        headers.shrink_to_fit();
        Ok(Ok(FlowIndex {
            headers,
            members,
            build_steps: self.build_steps,
            truncation: self.truncation,
        }))
    }
}

/// The outcome stored for `segment` (at `generation`) in store directory `dir`. Err says
/// why there is none to read: no file yet, or one this reader cannot use.
pub fn load_stored(
    dir: &std::path::Path,
    segment: &str,
    generation: i64,
) -> Result<Result<FlowIndex, Unavailable>, String> {
    use std::io::Read;
    let path = stored_path(dir, segment);
    let file = std::fs::File::open(&path).map_err(|e| format!("{}: {e}", path.display()))?;
    let mut bytes = Vec::new();
    file.take(STORED_MAX_BYTES + 1)
        .read_to_end(&mut bytes)
        .map_err(|e| format!("{}: {e}", path.display()))?;
    if bytes.len() as u64 > STORED_MAX_BYTES {
        return Err(format!("{}: larger than a stored index", path.display()));
    }
    let stored: Stored =
        serde_json::from_slice(&bytes).map_err(|e| format!("{}: {e}", path.display()))?;
    drop(bytes);
    stored.into_outcome(segment, generation)
}

/// Store `stored` beside its segment in `dir`: written owner-only to a temporary file of
/// this process, synced, and renamed over any earlier file, so a reader sees a whole file
/// or none. Returns its path.
pub fn store(dir: &std::path::Path, stored: &Stored) -> Result<std::path::PathBuf, String> {
    use std::io::Write;
    let path = stored_path(dir, &stored.segment);
    let tmp = dir.join(format!(
        "{}{STORED_SUFFIX}.{}.tmp",
        stored.segment,
        std::process::id()
    ));
    let write = || -> std::io::Result<()> {
        let mut o = std::fs::OpenOptions::new();
        o.create(true).write(true).truncate(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            o.mode(0o600);
        }
        let mut f = std::io::BufWriter::new(o.open(&tmp)?);
        serde_json::to_writer(&mut f, stored)?;
        f.flush()?;
        f.get_ref().sync_all()?;
        drop(f);
        std::fs::rename(&tmp, &path)
    };
    write().map_err(|e| {
        let _ = std::fs::remove_file(&tmp);
        format!("{}: {e}", path.display())
    })?;
    Ok(path)
}

/// The admitted symbols and their resolved CALLS adjacency: a CSR of callees over
/// [`Node`]s, plus the caller count derived from the same CSR.
struct Graph {
    nodes: Vec<Node>,
    /// `off[i]..off[i+1]` is node `i`'s callees, as node indices.
    off: Vec<u32>,
    dst: Vec<u32>,
    /// The same edges transposed: `callers_off[i]..callers_off[i+1]` is node `i`'s callers,
    /// in the ascending node order the transpose pass produced. Built once, because
    /// `rank_seeds` needs the caller SIDE of an edge to build the freshness input
    /// (WS-38c-b decision r4-4) and a downstream CSR cannot answer that.
    callers_off: Vec<u32>,
    callers_dst: Vec<u32>,
    /// Distinct resolved callees per node, which is the CSR's own degree.
    callees: Vec<u32>,
    /// Distinct resolved callers per node, counted in the same pass that built the CSR.
    callers: Vec<u32>,
    /// Admitted symbols (not local, in a resolved file), including the ones no resolved
    /// call touches and that therefore have no [`Node`].
    admitted: u64,
    /// Admitted symbols the community projection did not place.
    unclassified: u64,
    /// Admitted symbols whose `exported` flag was true.
    exported: u64,
}

impl Graph {
    fn callee_slice(&self, i: u32) -> &[u32] {
        &self.dst[self.off[i as usize] as usize..self.off[i as usize + 1] as usize]
    }

    /// Node `i`'s callers, in ascending node order.
    fn callers_of(&self, i: u32) -> &[u32] {
        &self.callers_dst
            [self.callers_off[i as usize] as usize..self.callers_off[i as usize + 1] as usize]
    }
}

fn exceeds_retention_limit(retained: u64, steps: u64, limits: Limits) -> bool {
    retained + steps > limits.max_retained_steps
}

/// Copy only the prefix that can appear in the answer, with capacity bounded to its length.
fn listed_steps(visited: &[usize], max_steps_listed: usize) -> Vec<usize> {
    visited[..visited.len().min(max_steps_listed)].to_vec()
}

/// Deduplicated walks retained under the answer's global listed-step budget.
#[derive(Default)]
struct RetainedWalks {
    steps: u64,
    keyed: Vec<(Vec<usize>, Walk)>,
    index: BTreeMap<[u8; 32], usize>,
}

impl RetainedWalks {
    /// Fold duplicates before charging; otherwise retain a bounded step prefix or count the
    /// rejected walk's full size so truncation explains all discarded resident data.
    fn admit(
        &mut self,
        key: [u8; 32],
        rank: usize,
        mut walk: Walk,
        limits: Limits,
        truncation: &mut Truncation,
    ) {
        if let Some(&at) = self.index.get(&key) {
            self.keyed[at].0.push(rank);
            self.keyed[at].1.origins.extend(walk.origins);
            return;
        }

        let retained_steps = walk.visited.len().min(limits.max_steps_listed) as u64;
        // Reject only this new set; later seeds may fold into an already retained set without
        // consuming budget, so filling the cap is not a reason to stop the seed loop.
        if exceeds_retention_limit(self.steps, retained_steps, limits) {
            truncation.dropped_retained += walk.visited.len() as u64;
            return;
        }
        self.steps += retained_steps;
        walk.visited = listed_steps(&walk.visited, limits.max_steps_listed);
        self.index.insert(key, self.keyed.len());
        self.keyed.push((vec![rank], walk));
    }
}

/// The flows of an opened snapshot, read-only like `impact`, with no build budget: the
/// `index flows` command answers whatever the repository costs.
pub fn flows_for(snapshot: &super::reader::Snapshot, limits: Limits) -> Result<Flows, String> {
    flows_with(snapshot, limits, BuildBudget::unlimited()).map_err(|e| match e {
        FlowError::Failed(e) => e,
        FlowError::Unavailable(u) => u.cause().to_string(),
    })
}

/// The flows of an opened snapshot under `budget`.
///
/// Nothing this reads is cached on the snapshot: the exported flags come from a
/// query-local connection and the areas projection is dropped on return, so the only
/// thing a flows build can leave resident is what its caller keeps ([`FlowIndex`]).
pub fn flows_with(
    snapshot: &super::reader::Snapshot,
    limits: Limits,
    budget: BuildBudget,
) -> Result<Flows, FlowError> {
    flows_metered(snapshot, limits, &mut Meter::new(budget))
}

fn flows_metered(
    snapshot: &super::reader::Snapshot,
    limits: Limits,
    meter: &mut Meter,
) -> Result<Flows, FlowError> {
    let seg = &snapshot.seg;
    let counts = seg.counts();
    // One row per symbol is read back from the store.
    meter.charge(u64::from(counts.symbols))?;
    // A store that disagrees with the segment fails the same way on every try, so it is the
    // segment's outcome; a read that failed is not.
    let exported = snapshot
        .exported_flags_uncached()?
        .map_err(Unavailable::Failed)?;
    // The areas projection is not metered inside, so the clock is read before it starts as
    // well as after it: a build already past its time net does not begin the heaviest pass.
    meter.check_time()?;
    meter.charge(areas_cost(seg, snapshot.resolved_files())?)?;
    let areas = area_by_symbol(snapshot)?;
    meter.check_time()?;
    flows_of(
        seg,
        snapshot.resolved_files(),
        &areas,
        limits,
        Some(&|s| exported.get(s as usize).copied()),
        meter,
    )
}

/// The visits the areas projection can make, charged before it runs
/// ([`super::areas::ProjectionBound::visits`]): one scan of every symbol row, then the
/// admitted symbols (the global symbols of resolver-backed files) and the edge records
/// incident to them, once to project them and once per propagation pass the mode allows.
/// An upper bound read off the segment before the work, so it is deterministic and a budget
/// that cannot afford it refuses before the work starts rather than part-way in.
///
/// The projection's part is charged, not the segment's: a repository that is mostly
/// unresolved languages (or locals) with a small resolver-backed part runs the standard
/// mode's 20 passes over that small part only, and charging every symbol and edge of the
/// segment 21 times refused such a repository its flows for a graph the build handles in
/// milliseconds. The mode is the projection's own ([`super::areas::is_large`]).
pub fn areas_cost(seg: &Segment, resolved: &[bool]) -> Result<u64, String> {
    Ok(super::areas::projection_bound(seg, resolved)?.visits())
}

/// Each symbol's area id, indexed by symbol id; [`UNCLASSIFIED`] where the projection placed
/// none.
///
/// PAR-SYM-09 classifies a flow against the *community* layer, and WS-38b's areas are that
/// layer at symbol granularity. The file-level communities the reader computes cannot serve
/// here: they are the connected components of the file-level `structure` graph, and a
/// resolved CALL needs an import to exist, so its two ends are always in the SAME component.
/// Every flow would therefore be `intra` and the classification would carry no information.
/// Areas are communities over resolved symbol edges, so a call from one subsystem into
/// another really does cross one.
///
/// The ids come from [`super::areas::communities`], the same projection and propagation as
/// `index areas` without its ranked answer: a flow only compares ids (its community count
/// and class), so the labels and per-member strings of the answer were pure transient
/// (C-FLOWS measured them at most of a 100k-symbol build's peak). Every member the
/// propagation placed has an id, listed in the answer or not.
///
/// A dense vector rather than a map: four bytes per symbol, in one allocation the build
/// frees whole, where a tree map of the same entries is several times that in small nodes.
fn area_by_symbol(snapshot: &super::reader::Snapshot) -> Result<Vec<u32>, String> {
    let communities = super::areas::communities(
        &snapshot.seg,
        snapshot.resolved_files(),
        super::areas::DEFAULT_SEED,
    )?;
    Ok(communities
        .into_iter()
        .map(|c| c.unwrap_or(UNCLASSIFIED))
        .collect())
}

/// The flows of one stored generation's graph segment.
///
/// `resolved` is the snapshot's per-file table of which files have a scope resolver, so a
/// symbol whose file cannot resolve a call is not admitted at all. A test or fixture symbol
/// (the class `testkind` stored on its row: its own, or its file's) is never a seed.
/// `areas_of` holds, per symbol id,
/// the symbol-granularity area that holds it, which is the partition the intra/cross
/// classification reads; it comes from WS-38b's `areas.rs` and not from the file-level
/// communities in the reader, which cannot separate the two ends of a resolved call.
/// `exported` is read from the store, keyed by symbol id, because the CSR segment does not
/// carry the flag and PAR-SYM-09's ×2 needs it. `meter` is the build budget.
pub fn flows_of(
    seg: &Segment,
    resolved: &[bool],
    areas_of: &[u32],
    limits: Limits,
    exported: Option<&dyn Fn(u32) -> Option<bool>>,
    meter: &mut Meter,
) -> Result<Flows, FlowError> {
    let graph = build_graph(seg, resolved, areas_of, exported, meter)?;
    let (ranked, pool, candidates, mut truncation) = rank_seeds(&graph, limits);
    let mut seeds: Vec<Seed> = ranked.iter().map(|&i| seed_of(&graph, i)).collect();
    seeds.sort_by(|a, b| {
        b.score
            .partial_cmp(&a.score)
            .expect("scores are finite")
            .then_with(|| a.path.cmp(&b.path))
            .then_with(|| a.line.cmp(&b.line))
            .then_with(|| a.name.cmp(&b.name))
    });

    // One flow per distinct reachability set, keyed by a fixed-size digest of its sorted
    // node indices so the retained dedup index does not grow with walk length.
    //
    // The retention budget is GLOBAL (WS-38c-b decision r4-2). Each walk's class and label
    // summaries use the complete set, but its retained step vector is replaced by a new
    // allocation no larger than `MAX_STEPS_LISTED`; only those rows count against
    // `MAX_RETAINED_STEPS`. A walk that would exceed the remaining budget is dropped and
    // counted rather than silently shortening another flow's answer.
    let seed_areas = ranked_seed_areas(&graph, &ranked);
    let mut retained = RetainedWalks::default();
    for (rank, &seed) in ranked.iter().enumerate() {
        let mut walk = walk(&graph, seed, &limits, &mut truncation, meter)?;
        walk.full_len = walk.visited.len();
        let (area_count, areas) = area_summary(&graph, &walk.visited, &seed_areas);
        walk.area_count = area_count;
        walk.areas = areas;
        let label_steps: Vec<Step> = walk
            .visited
            .iter()
            .map(|&i| {
                let node = &graph.nodes[i];
                Step {
                    node: node.graph_node,
                    name: node.name.clone(),
                    path: String::new(),
                    line: node.line,
                }
            })
            .collect();
        walk.label_stem = shared_stem(&label_steps);
        if walk.visited.len() < limits.min_steps {
            truncation.dropped_under_min_steps += 1;
            continue;
        }
        // The reachability set, computed before deduplication and retention, because both
        // decisions are about the SET rather than the walk.
        let key: [u8; 32] = {
            let mut set: Vec<u32> = walk.visited.iter().map(|&v| v as u32).collect();
            set.sort_unstable();
            let mut digest = sha2::Sha256::new();
            for node in set {
                digest.update(node.to_le_bytes());
            }
            digest.finalize().into()
        };
        retained.admit(key, rank, walk, limits, &mut truncation);
    }
    let mut flows: Vec<Flow> = retained
        .keyed
        .into_iter()
        .map(|(ranks, walk)| {
            let flow_seeds: Vec<Seed> = ranks.iter().map(|&r| seeds[r].clone()).collect();
            flow(&graph, flow_seeds, walk, limits)
        })
        .collect();
    // Summed over EVERY flow built, before the MAX_FLOWS cut: the counter means steps the
    // run did not list, and a flow the run did not list at all still had steps it did not
    // list. Summing after the cut would understate exactly the run that did the most work.
    truncation.truncated_step_lists = flows.iter().map(|f| f.steps_omitted).sum();
    // Every visited node is a scored candidate's callee: the start of every walk is a
    // candidate, and any deeper step is reached by following a candidate's callee edge. The
    // deduplicated candidate envelope therefore already covers all flow steps, listed or not.
    flows.sort_by(|a, b| {
        b.seeds[0]
            .score
            .partial_cmp(&a.seeds[0].score)
            .expect("scores are finite")
            .then_with(|| a.label.cmp(&b.label))
    });
    if flows.len() > limits.max_flows {
        truncation.dropped_flows = (flows.len() - limits.max_flows) as u64;
        flows.truncate(limits.max_flows);
    }

    Ok(Flows {
        command: "flows",
        entry_points: seeds,
        flows,
        candidate_paths: candidates,
        symbols_considered: graph.admitted,
        unclassified_symbols: graph.unclassified,
        exported_symbols: graph.exported,
        candidates: pool,
        call_edges: graph.dst.len() as u64,
        caps: Caps {
            max_candidates: limits.max_candidates,
            max_depth: limits.max_depth,
            max_branching: limits.max_branching,
            min_steps: limits.min_steps,
            max_flows: limits.max_flows,
            max_steps_listed: limits.max_steps_listed,
            max_retained_steps: limits.max_retained_steps,
        },
        truncated: truncation.any(),
        truncation,
        name_classes: publish_name_classes(),
    })
}

/// One published name-multiplier row, one per class: three `command` prefixes share one
/// class, so the answer publishes classes rather than prefixes.
fn publish_name_classes() -> Vec<NameClass> {
    let mut out: Vec<NameClass> = Vec::new();
    for rule in NAME_RULES {
        let name = rule.class.to_string();
        if out.iter().any(|r| r.name == name) {
            continue;
        }
        out.push(NameClass {
            name,
            prefix: rule.prefix.unwrap_or_default().to_string(),
            multiplier: rule.multiplier,
        });
    }
    out
}

/// Collect the admitted symbols, their resolved CALLS CSR, and both call counts.
///
/// A symbol is admitted when it is not local to a function body and its file has a
/// resolver: a symbol of an unresolved file could never have a resolved call edge, so it
/// would score zero callers and zero callees forever. An edge is admitted only when its
/// layer is `symbol` and its kind is `CALLS`, which is PAR-SYM-09's "only built on
/// resolved edges"; the lexical `structure` and `flow` layers are a different graph.
///
/// Only an admitted symbol at one end of an admitted call becomes a [`Node`]. A symbol no
/// resolved call touches can be neither a seed (it has no callee) nor a step (nothing
/// calls it), so materialising its name, path and kind would only be resident transient:
/// on a 100k-symbol index that was most of the build's peak. It is still counted in the
/// admitted, unclassified and exported totals. Nodes keep symbol order, so every index
/// order below — callee slices, caller slices, tie-breaks — is what it was when every
/// admitted symbol had a node.
fn build_graph(
    seg: &Segment,
    resolved: &[bool],
    areas_of: &[u32],
    exported: Option<&dyn Fn(u32) -> Option<bool>>,
    meter: &mut Meter,
) -> Result<Graph, FlowError> {
    let symbols = seg.counts().symbols;
    let files = seg.counts().files;
    let area_of = |s: u32| areas_of.get(s as usize).copied().unwrap_or(UNCLASSIFIED);
    let is_exported = |s: u32| exported.and_then(|f| f(s)).unwrap_or(false);

    // Pass 1: admit, count, and read each admitted symbol's outgoing CALLS once, as
    // (caller, callee) symbol ids.
    let mut admitted = vec![false; symbols as usize];
    let (mut n_admitted, mut unclassified, mut n_exported) = (0u64, 0u64, 0u64);
    let mut pairs: Vec<(u32, u32)> = Vec::new();
    for s in 0..symbols {
        let row = seg.symbol(s)?;
        if row.local || !resolved.get(row.file as usize).copied().unwrap_or(false) {
            continue;
        }
        admitted[s as usize] = true;
        n_admitted += 1;
        // The areas projection is the community layer, and it does not cover every admitted
        // symbol: in large-graph mode a node of degree below MIN_DEGREE is dropped, and
        // an edge below the confidence floor never enters the CSR. A symbol with no area
        // is UNCLASSIFIED, and giving it a sentinel that then counts as a community
        // would report a flow as `cross` because the propagation declined to place one
        // of its steps — an artefact of the admission rule dressed up as a finding. So
        // the sentinel is dropped from the count, and the answer reports how many
        // symbols the partition did not cover.
        if area_of(s) == UNCLASSIFIED {
            unclassified += 1;
        }
        if is_exported(s) {
            n_exported += 1;
        }
        let edges =
            seg.neighbours::<csr::Edge>(Direction::Downstream.adjacency(), seg.symbol_node(s))?;
        meter.charge(1 + edges.len() as u64)?;
        for edge in edges {
            if seg.layer(edge.layer) != "symbol" || seg.edge_kind(edge.kind) != "CALLS" {
                continue;
            }
            let Some(other) = edge.node.checked_sub(files) else {
                continue;
            };
            // `other` is a graph node id, not a symbol-row index, so a node past the
            // segment's symbol count is not an admitted symbol and is skipped rather than
            // indexed. `areas.rs` guards the same lookup for the same reason.
            //
            // Mutation row M3 replaced this guard with an unchecked index and nothing
            // failed, which is the correct outcome: `csr::edge_query` joins BOTH endpoints
            // through `seg_syms` and drops the edge when either end is not in the segment
            // (`csr.rs:936-937`), so a symbol-layer edge's node id is always in range on a
            // well-formed index. The guard is kept for the same reason as `areas.rs`'s —
            // a bounds check that costs one comparison and turns a future CSR change into
            // a wrong answer rather than a panic — but it is recorded unreachable rather
            // than claimed as covered, and the arithmetic is on `csr.rs` rather than here.
            if other >= symbols || other == s {
                continue;
            }
            pairs.push((s, other));
        }
    }
    // A callee is admitted on the same rule as a caller, and it may come later in symbol
    // order than the call that reached it, so the filter runs once every symbol is known.
    pairs.retain(|&(_, callee)| admitted[callee as usize]);
    // Sorting then deduplicating keeps each call once without a set the size of the edge
    // list beside it.
    pairs.sort_unstable();
    pairs.dedup();

    // Pass 2: a node per symbol at either end of a call, in symbol order.
    let mut slot = vec![u32::MAX; symbols as usize];
    for &(a, b) in &pairs {
        slot[a as usize] = 0;
        slot[b as usize] = 0;
    }
    drop(admitted);
    let mut nodes: Vec<Node> = Vec::new();
    // Symbols are numbered file by file, so the previous node's path is the one to share.
    let mut file_path: Option<(u32, Rc<str>)> = None;
    let mut kinds: BTreeMap<u8, Rc<str>> = BTreeMap::new();
    for s in 0..symbols {
        if slot[s as usize] == u32::MAX {
            continue;
        }
        slot[s as usize] = nodes.len() as u32;
        let row = seg.symbol(s)?;
        let path = match &file_path {
            Some((f, p)) if *f == row.file => p.clone(),
            _ => {
                let p: Rc<str> = seg.file_path(row.file).unwrap_or_default().into();
                file_path = Some((row.file, p.clone()));
                p
            }
        };
        let kind = kinds
            .entry(row.kind)
            .or_insert_with(|| seg.symbol_kind(row.kind).into())
            .clone();
        nodes.push(Node {
            graph_node: seg.symbol_node(s),
            name: seg.name(row.name).unwrap_or_default(),
            path,
            line: row.line,
            kind,
            area: area_of(s),
            exported: is_exported(s),
            test: super::testkind::TestClass::from_u8(row.test).is_test_like(),
        });
    }
    nodes.shrink_to_fit();
    // The slot map is monotone in symbol order, so the remapped pairs stay sorted.
    for pair in &mut pairs {
        *pair = (slot[pair.0 as usize], slot[pair.1 as usize]);
    }
    drop(slot);

    let mut off = vec![0u32; nodes.len() + 1];
    let mut dst: Vec<u32> = Vec::with_capacity(pairs.len());
    let mut callers = vec![0u32; nodes.len()];
    let mut callees = vec![0u32; nodes.len()];
    for (from, to) in pairs {
        dst.push(to);
        callees[from as usize] += 1;
        callers[to as usize] += 1;
        off[from as usize + 1] += 1;
    }
    for i in 0..nodes.len() {
        off[i + 1] += off[i];
    }
    // The same edges transposed, in the CSR's own buffers: a counting pass then a prefix sum
    // then a fill in ascending `from` order, so each node's caller slice is ascending too and
    // the freshness set built from it is in a deterministic order.
    let mut callers_off = vec![0u32; nodes.len() + 1];
    let mut callers_dst: Vec<u32> = vec![0u32; dst.len()];
    for to in &dst {
        callers_off[*to as usize + 1] += 1;
    }
    // The prefix sum runs first, so `callers_off[i]` is node `i`'s caller-slice START for
    // every `i` below the last entry. The fill cursor is that array's prefix, taken BEFORE
    // the last entry is accumulated — hence the slice, not the whole vector.
    //
    // `clone_from_slice` rather than an index loop because the copy is whole-array, which is
    // what `needless_range_loop` asks for.
    for i in 0..nodes.len() {
        callers_off[i + 1] += callers_off[i];
    }
    let mut fill = vec![0u32; nodes.len()];
    fill.clone_from_slice(&callers_off[..nodes.len()]);
    for from in 0..nodes.len() {
        for &to in &dst[off[from] as usize..off[from + 1] as usize] {
            callers_dst[fill[to as usize] as usize] = from as u32;
            fill[to as usize] += 1;
        }
    }
    Ok(Graph {
        nodes,
        off,
        dst,
        callers_off,
        callers_dst,
        callees,
        callers,
        admitted: n_admitted,
        unclassified,
        exported: n_exported,
    })
}

/// Communities whose nodes can become ranked flow origins, rather than every graph community.
fn ranked_seed_areas(graph: &Graph, ranked: &[u32]) -> BTreeSet<u32> {
    ranked
        .iter()
        .map(|&seed| graph.nodes[seed as usize].area)
        .filter(|&area| area != UNCLASSIFIED)
        .collect()
}

/// Count every community in the walk, retaining only ids a folded seed origin can add.
fn area_summary(
    graph: &Graph,
    visited: &[usize],
    seed_areas: &BTreeSet<u32>,
) -> (usize, BTreeSet<u32>) {
    let complete: BTreeSet<u32> = visited
        .iter()
        .map(|&i| graph.nodes[i].area)
        .filter(|&area| area != UNCLASSIFIED)
        .collect();
    let count = complete.len();
    let origin_relevant = complete.intersection(seed_areas).copied().collect();
    (count, origin_relevant)
}

/// Score every symbol with at least one resolved callee, then keep the top
/// [`MAX_CANDIDATES`] in rank order.
///
/// The scored candidates are also collected in full, before the cap: a caller edge raises a
/// symbol's `callers` count, which is the denominator of its score, so the file of a caller of
/// an UNSELECTED candidate still shaped a score the answer reports (WS-38c-b decision r4-4).
/// Those paths are the freshness input, and taking them before the cut is what makes it so.
fn rank_seeds(graph: &Graph, limits: Limits) -> (Vec<u32>, u64, Vec<String>, Truncation) {
    let mut scored: Vec<(f64, u32)> = Vec::new();
    for i in 0..graph.nodes.len() {
        // A symbol with no resolved callee reaches nothing, so it is not an entry point
        // of anything the walk could report.
        if graph.callees[i] == 0 {
            continue;
        }
        let node = &graph.nodes[i];
        // A test is not where the program's execution starts (C-FLOWS): left unscored, it
        // is neither a seed nor a candidate, while its calls still count as callers of
        // what it drives.
        if node.test {
            continue;
        }
        let callers = graph.callers[i] as f64;
        let callees = graph.callees[i] as f64;
        let ratio = callees / (callers + 1.0);
        let rule = class_of(&node.name);
        let score = ratio * if node.exported { 2.0 } else { 1.0 } * rule.multiplier;
        scored.push((score, i as u32));
    }
    scored.sort_by(|a, b| {
        b.0.partial_cmp(&a.0)
            .expect("scores are finite")
            .then_with(|| {
                let (x, y) = (&graph.nodes[a.1 as usize], &graph.nodes[b.1 as usize]);
                x.path
                    .cmp(&y.path)
                    .then_with(|| x.line.cmp(&y.line))
                    .then_with(|| x.name.cmp(&y.name))
            })
    });
    let pool = scored.len();
    // Keep the complete scoring envelope deterministic for freshness checks after the
    // answer's ranked seeds and listed flow steps have been prioritized by `index::flows`.
    // The checked prefix is selected there; this list remains complete for callers and
    // callees that shaped scores, including candidates beyond the output cap.
    let mut candidate_paths = Vec::new();
    let mut seen_paths = BTreeSet::new();
    for (_, i) in &scored {
        let path = graph.nodes[*i as usize].path.to_string();
        if seen_paths.insert(path.clone()) {
            candidate_paths.push(path);
        }
    }
    let mut dependencies = BTreeSet::new();
    for (_, i) in &scored {
        for &node in graph.callers_of(*i).iter().chain(graph.callee_slice(*i)) {
            let path = graph.nodes[node as usize].path.to_string();
            if !seen_paths.contains(&path) {
                dependencies.insert(path);
            }
        }
    }
    candidate_paths.extend(dependencies);
    let mut truncation = Truncation::default();
    if pool > limits.max_candidates {
        truncation.dropped_candidates = (pool - limits.max_candidates) as u64;
        scored.truncate(limits.max_candidates);
    }
    (
        scored.into_iter().map(|(_, i)| i).collect(),
        pool as u64,
        candidate_paths,
        truncation,
    )
}

/// One candidate's scored row.
fn seed_of(graph: &Graph, i: u32) -> Seed {
    let node = &graph.nodes[i as usize];
    let callers = graph.callers[i as usize] as u64;
    let callees = graph.callees[i as usize] as u64;
    let ratio = callees as f64 / (callers + 1) as f64;
    let rule = class_of(&node.name);
    Seed {
        node: node.graph_node,
        name: node.name.clone(),
        path: node.path.to_string(),
        line: node.line,
        kind: node.kind.to_string(),
        callers,
        callees,
        callees_ratio: ratio,
        exported: node.exported,
        name_class: rule.class.to_string(),
        name_multiplier: rule.multiplier,
        score: ratio * if node.exported { 2.0 } else { 1.0 } * rule.multiplier,
    }
}

/// One bounded DFS's result.
struct Walk {
    /// The nodes the walk reached after the seed, in visit order. The seed is not one of
    /// them: PAR-SYM-09's "at least 3 steps" counts steps taken from the entry point, so
    /// the seed is the origin of a flow rather than one of its steps.
    visited: Vec<usize>,
    /// The node indices of the seeds whose walk produced this reachability set. One walk per
    /// distinct set, so a set two seeds reach is one `Walk` carrying both origins: the
    /// classification reads them because a flow called from one community into a chain inside
    /// another crosses a boundary (WS-38c-b r3-5).
    origins: Vec<usize>,
    /// The distance from the seed to the furthest visited node.
    depth: u32,
    /// Number of communities in the complete walk.
    area_count: usize,
    /// Walk communities in the ranked seed-area set, sufficient to merge origins without
    /// retaining every community reached by this walk.
    areas: BTreeSet<u32>,
    /// Shared label prefix computed over the complete walk before retention truncates it.
    label_stem: Option<String>,
    /// Complete walk size, used to report omitted steps after retaining only its prefix.
    full_len: usize,
}

/// A bounded depth-first walk from one seed.
///
/// `visited` doubles as the cycle guard, which is what makes the walk terminate on a cycle
/// in the call graph. The stack is explicit rather than recursive: the depth is bounded at
/// ten, but this index does not want a call stack that grows with a repository.
///
/// Two per-node flags, because "already in the answer" and "may be expanded" are different
/// questions, and reading them as one makes the walk's answer depend on which route the
/// stack happened to take first.
///
/// `expanded_at` is the second. A symbol reached again by a SHORTER route is expanded a
/// second time, and there are at most `max_depth` distinct route lengths to expand at, which
/// is what terminates the loop on a cycle.
///
/// `in_answer` is the first: it holds a symbol once in the step list. Sharing one flag for
/// both, or skipping the queue for a symbol already listed, loses steps. The callee loop
/// refuses to LIST a symbol twice but still QUEUES it, because the route that listed it may
/// have been the deep one and this may be the short one. Refusing the queue instead makes
/// the answer depend on which route the stack reached a symbol by: a symbol first listed
/// near the depth cap can never be re-listed where its own children are still in reach, so
/// those children go missing although the walk reaches them.
/// `a_symbol_first_reached_down_the_long_route_is_queued_again_by_the_short_one` in
/// `tests/flows.rs` is the fixture: a hub nine hops out on one route and two on another
/// loses the leaf beneath it.
///
/// Every expansion is charged to `meter`: one step for the node and one per callee it
/// scans, so a walk's cost is the visits it makes rather than the steps it lists.
fn walk(
    graph: &Graph,
    seed: u32,
    limits: &Limits,
    truncation: &mut Truncation,
    meter: &mut Meter,
) -> Result<Walk, Unavailable> {
    let mut expanded_at: Vec<u32> = vec![u32::MAX; graph.nodes.len()];
    let mut in_answer = vec![false; graph.nodes.len()];
    let mut visited = Vec::with_capacity(limits.min_steps);
    let mut stack: Vec<(usize, u32)> = Vec::new();
    in_answer[seed as usize] = true;
    stack.push((seed as usize, 0));
    let mut deepest = 0u32;

    while let Some((node, depth)) = stack.pop() {
        // A re-expansion only happens on a strictly shorter route, so a symbol's subtree
        // is walked once per distinct shorter depth at most.
        //
        // Mutation row M5 dropped this guard and no test failed. Without it a node is
        // expanded once per PUSH rather than once per distinct depth, so on a graph where
        // the same node is pushed at several depths the answer grows — but `visited_set`
        // still refuses to push a node twice, and each expansion adds at most
        // `max_branching` steps, so the two agree on every graph the chain and fan fixtures
        // build. Recorded as equivalent on those fixtures rather than claimed as covered.
        if expanded_at[node] <= depth {
            continue;
        }
        expanded_at[node] = depth;
        meter.charge(1 + graph.callee_slice(node as u32).len() as u64)?;
        // `taken` counts the callees actually descended into, not the position in the
        // neighbour list: the branching cap is about how much of the fan a walk explores,
        // and a callee already visited is not exploration.
        let mut taken = 0usize;
        let mut stopped_branching = 0u64;
        let mut stopped_depth = 0u64;
        for &callee in graph.callee_slice(node as u32) {
            // A symbol already in the step list is not a step again, but it is still QUEUED
            // at this depth: the route that listed it may have been the long one, and this is
            // the shorter one. Refusing the queue is what made the walk's answer depend on
            // which route the stack reached a symbol by — a symbol first listed near the depth
            // cap could never be re-listed where its own children are still in reach, so
            // those children went missing although the walk reaches them.
            //
            // It is not exploration, so it does not consume the branching budget, and a
            // re-queue cannot lose a step, so neither bound below may count it. Testing the
            // bounds first would report truncation for a cycle that returns to a symbol the
            // walk already holds: `truncated=true` with every counter counting nothing, which
            // is exactly the "a short answer read as a truncated one" this row exists to
            // avoid. `expanded_at` still refuses the push unless this really is a shorter
            // route, and that is what bounds the stack.
            let first_time = !in_answer[callee as usize];
            if first_time {
                // Both counters count every callee the bound stopped, not the node it stopped
                // at: the walk keeps scanning so a six-way fan under a cap of four reports
                // the two it did not take rather than one per node.
                if taken >= limits.max_branching {
                    stopped_branching += 1;
                    continue;
                }
                if depth + 1 > limits.max_depth {
                    stopped_depth += 1;
                    continue;
                }
                in_answer[callee as usize] = true;
                visited.push(callee as usize);
                taken += 1;
            }
            // A re-queue is only worth making when this depth is inside the cap. Pushing
            // beyond it would raise `deepest` past `max_depth` while admitting no eleventh
            // step — an answer whose reported depth contradicts the cap printed beside it.
            // `expanded_at` refuses the expansion anyway, so skipping the push changes no
            // step; it only keeps the reported depth honest.
            if depth < limits.max_depth {
                deepest = deepest.max(depth + 1);
                stack.push((callee as usize, depth + 1));
            }
        }
        truncation.truncated_at_branching += stopped_branching;
        truncation.truncated_at_depth += stopped_depth;
    }
    Ok(Walk {
        visited,
        origins: vec![seed as usize],
        depth: deepest,
        area_count: 0,
        areas: BTreeSet::new(),
        label_stem: None,
        full_len: 0,
    })
}

/// One flow's reported rows, from one walk.
fn flow(graph: &Graph, seeds: Vec<Seed>, walk: Walk, limits: Limits) -> Flow {
    let listed = walk.visited.len().min(limits.max_steps_listed);
    let steps: Vec<Step> = walk.visited[..listed]
        .iter()
        .map(|&i| {
            let node = &graph.nodes[i];
            Step {
                node: node.graph_node,
                name: node.name.clone(),
                path: node.path.to_string(),
                line: node.line,
            }
        })
        .collect();
    // A complete count plus the intersection with ranked seed areas is enough to fold
    // origins exactly, without retaining a traversal-sized set for every distinct walk.
    let mut communities = walk.area_count;
    let mut origin_areas = BTreeSet::new();
    for &origin in &walk.origins {
        let area = graph.nodes[origin].area;
        if area != UNCLASSIFIED && origin_areas.insert(area) && !walk.areas.contains(&area) {
            communities += 1;
        }
    }
    let class = if communities > 1 {
        FlowClass::Cross
    } else {
        FlowClass::Intra
    };
    let (label, rule) = match walk.label_stem {
        Some(stem) => (stem, LabelRule::NameStem),
        None => (
            seeds.first().map(|s| s.name.clone()).unwrap_or_default(),
            LabelRule::SeedName,
        ),
    };
    Flow {
        label,
        label_rule: rule,
        class,
        seeds,
        steps,
        steps_omitted: (walk.full_len - listed) as u64,
        depth: walk.depth,
        communities: communities as u64,
    }
}

/// The longest whole-word prefix at least [`LABEL_MIN_MEMBERS`] visited steps share, or
/// `None`. The common prefix is cut back to a whole identifier so the label reads as a
/// name rather than a fragment: `Harvest` from `HarvestOne`/`HarvestTwo`, not `Harv`.
fn shared_stem(steps: &[Step]) -> Option<String> {
    if steps.len() < LABEL_MIN_MEMBERS {
        return None;
    }
    let mut common = steps[0].name.as_str();
    for step in &steps[1..] {
        // The shared prefix of `common` and `name`, cut at a char boundary.
        let shared = common
            .char_indices()
            .zip(step.name.chars())
            .take_while(|((_, a), b)| *a == *b)
            .map(|((i, c), _)| i + c.len_utf8())
            .last()
            .unwrap_or(0);
        common = &common[..shared];
        if common.is_empty() {
            return None;
        }
    }
    let word = common
        .rfind(|c: char| !c.is_alphanumeric())
        .map_or(common, |i| &common[..i]);
    let stem = word.trim_end_matches(|c: char| !c.is_alphanumeric());
    // A stem equal to a whole listed name is a name, not a shared prefix, so it does not
    // qualify; `min_steps` symbols named `Harvest` share nothing beyond that name.
    (stem.len() >= 2 && !steps.iter().all(|s| s.name == stem)).then(|| stem.to_string())
}

#[cfg(test)]
mod stored_tests {
    use super::{
        FlowClass, FlowEntry, FlowError, FlowHeader, FlowIndex, Member, Stored, Unavailable,
        load_stored, store, stored_path,
    };

    fn index() -> FlowIndex {
        let header = |id: u32| FlowHeader {
            id,
            label: format!("F{id}"),
            class: FlowClass::Cross,
            entry: FlowEntry {
                name: format!("F{id}"),
                path: "a.go".into(),
                line: 3,
            },
        };
        let member = |node, flow, position| Member {
            node,
            flow,
            position,
        };
        let mut index = FlowIndex::from_parts(
            vec![header(0), header(1)],
            vec![member(7, 1, 2), member(4, 0, 0), member(7, 0, 1)],
        );
        index.build_steps = 42;
        index.truncation.dropped_flows = 3;
        index.truncation.truncated_step_lists = 11;
        index
    }

    const SEG: &str = "graph.9.0123456789abcdef.csr";

    fn stored_of(built: Result<FlowIndex, Unavailable>) -> Stored {
        Stored::of(SEG, 9, built.map_err(FlowError::from)).unwrap()
    }

    // C-FLOWS: a reader gets back exactly the index the build stored, for the segment and
    // generation it reads, through the file.
    #[test]
    fn a_stored_index_round_trips_through_its_file() {
        let dir = tempfile::tempdir().unwrap();
        let built = index();
        let path = store(dir.path(), &stored_of(Ok(built.clone()))).unwrap();
        assert_eq!(path, stored_path(dir.path(), SEG));
        let back = load_stored(dir.path(), SEG, 9).unwrap().unwrap();
        assert_eq!(back.members, built.members);
        assert_eq!(back.build_steps, 42);
        // the bounds the build ran into come back with it, so a reader can say so
        assert_eq!(back.truncation, built.truncation);
        assert_eq!(
            back.truncation.membership_bounds().collect::<Vec<_>>(),
            [
                ("flows_truncated:flows", 3),
                ("flows_truncated:step_lists", 11)
            ]
        );
        assert_eq!(back.headers.len(), 2);
        assert_eq!(back.headers[1].label, "F1");
        assert_eq!(back.headers[1].class, FlowClass::Cross);
        assert_eq!(back.headers[1].entry, built.headers[1].entry);
        assert_eq!(back.of_node(7).len(), 2);
        // nothing but the stored file is left behind
        let names: Vec<String> = std::fs::read_dir(dir.path())
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        assert_eq!(names, [format!("{SEG}.flows")]);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).unwrap().permissions().mode();
            assert_eq!(mode & 0o777, 0o600, "owner-only, like the store");
        }
    }

    // Every outcome of a build that ran is stored as itself, a failure that repeats on the
    // segment included, so no build is retried within the generation; pending (no build
    // ran) has no stored form, and neither has a read that failed, which may not fail again.
    #[test]
    fn every_outcome_of_a_build_that_ran_is_stored_and_pending_is_not() {
        for (out, want) in [
            (Unavailable::Steps, "steps"),
            (Unavailable::Time, "time"),
            (Unavailable::Size, "size"),
            (Unavailable::Failed("store has 5 rows".into()), "error"),
        ] {
            let s = stored_of(Err(out.clone()));
            assert_eq!(s.unavailable.as_deref(), Some(want));
            assert_eq!(s.into_outcome(SEG, 9).unwrap().unwrap_err(), out);
        }
        let failed = stored_of(Err(Unavailable::Failed("more flows than 65,535".into())));
        assert_eq!(failed.error.as_deref(), Some("more flows than 65,535"));
        assert_eq!(
            failed.into_outcome(SEG, 9).unwrap().unwrap_err().cause(),
            "flows_unavailable:error"
        );
        assert!(Stored::of(SEG, 9, Err(Unavailable::Pending.into())).is_err());
        let read = Stored::of(SEG, 9, Err(FlowError::Failed("disk I/O error".into())))
            .expect_err("a failed read has no stored form");
        assert!(read.contains("disk I/O error"), "{read}");
    }

    // A file that does not fit what the reader reads is not used: another segment or
    // generation, another format or version, or malformed rows.
    #[test]
    fn a_stored_file_that_does_not_fit_is_not_read() {
        let s = || stored_of(Ok(index()));
        assert!(s().into_outcome(SEG, 10).is_err(), "another generation");
        assert!(
            s().into_outcome("graph.9.ffffffffffffffff.csr", 9).is_err(),
            "another segment of the same generation"
        );
        let mut other = s();
        other.format += 1;
        assert!(other.into_outcome(SEG, 9).is_err(), "another format");
        let mut other = s();
        other.version = "0.0.0-other".into();
        assert!(other.into_outcome(SEG, 9).is_err(), "another version");
        let mut short = s();
        short.members.pop();
        assert!(short.into_outcome(SEG, 9).is_err());
        let mut stray = s();
        stray.members[1] = 5;
        assert!(stray.into_outcome(SEG, 9).is_err());
        let mut unsorted = s();
        unsorted.members.swap(0, 3);
        assert!(unsorted.into_outcome(SEG, 9).is_err());
        let mut odd = s();
        odd.unavailable = Some("later".into());
        assert!(odd.into_outcome(SEG, 9).is_err());

        let dir = tempfile::tempdir().unwrap();
        assert!(load_stored(dir.path(), SEG, 9).is_err(), "no file yet");
        std::fs::write(stored_path(dir.path(), SEG), b"not json").unwrap();
        assert!(load_stored(dir.path(), SEG, 9).is_err(), "garbled");
    }

    // A stored index goes with its segment: the sweep after a new segment is written
    // removes the older segments' flow indexes and keeps the new one's.
    #[test]
    fn the_segment_sweep_takes_the_older_segments_flow_indexes() {
        let dir = tempfile::tempdir().unwrap();
        let names = [
            "graph.1.aaaaaaaaaaaaaaaa.csr",
            "graph.1.aaaaaaaaaaaaaaaa.csr.flows",
            "graph.2.bbbbbbbbbbbbbbbb.csr",
            "graph.2.bbbbbbbbbbbbbbbb.csr.flows",
            "index.db",
        ];
        for n in names {
            std::fs::write(dir.path().join(n), b"x").unwrap();
        }
        super::csr::sweep_segments(dir.path(), "graph.2.bbbbbbbbbbbbbbbb.csr");
        let mut left: Vec<String> = std::fs::read_dir(dir.path())
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        left.sort();
        assert_eq!(
            left,
            [
                "graph.2.bbbbbbbbbbbbbbbb.csr",
                "graph.2.bbbbbbbbbbbbbbbb.csr.flows",
                "index.db"
            ]
        );
    }

    // C-FLOWS review: an id past u16 fails the build instead of dropping flows.
    #[test]
    fn more_flows_than_the_index_can_number_fail_the_build() {
        use super::{Caps, Flow, Flows, LabelRule, Truncation};
        let flow = |i: usize| Flow {
            label: format!("F{i}"),
            label_rule: LabelRule::SeedName,
            class: FlowClass::Intra,
            seeds: Vec::new(),
            steps: Vec::new(),
            steps_omitted: 0,
            depth: 0,
            communities: 0,
        };
        let flows_of = |n: usize| Flows {
            command: "flows",
            entry_points: Vec::new(),
            flows: (0..n).map(flow).collect(),
            candidate_paths: Vec::new(),
            symbols_considered: 0,
            unclassified_symbols: 0,
            exported_symbols: 0,
            candidates: 0,
            call_edges: 0,
            caps: Caps {
                max_candidates: 0,
                max_depth: 0,
                max_branching: 0,
                min_steps: 0,
                max_flows: n,
                max_steps_listed: 0,
                max_retained_steps: 0,
            },
            truncated: false,
            truncation: Truncation::default(),
            name_classes: Vec::new(),
        };
        assert!(matches!(
            FlowIndex::of(&flows_of(usize::from(u16::MAX) + 2), 0),
            Err(Unavailable::Failed(e)) if e.contains("65,535")
        ));
        assert_eq!(FlowIndex::of(&flows_of(3), 0).unwrap().headers().len(), 3);
    }
}

#[cfg(test)]
mod tests {
    use super::{
        Graph, Limits, Node, RetainedWalks, Walk, area_summary, exceeds_retention_limit,
        rank_seeds, ranked_seed_areas,
    };

    #[test]
    fn retained_community_summary_is_bounded_by_ranked_origin_areas() {
        let graph = Graph {
            nodes: (0..20_000)
                .map(|i| Node {
                    graph_node: i,
                    name: format!("N{i}"),
                    path: format!("p{i}.go").into(),
                    line: 1,
                    kind: "function".into(),
                    area: i,
                    exported: false,
                    test: false,
                })
                .collect(),
            off: vec![0; 20_001],
            dst: Vec::new(),
            callers_off: vec![0; 20_001],
            callers_dst: Vec::new(),
            callees: vec![0; 20_000],
            callers: vec![0; 20_000],
            admitted: 0,
            unclassified: 0,
            exported: 0,
        };
        let seed_areas = ranked_seed_areas(&graph, &[19_999]);
        assert_eq!(seed_areas, [19_999].into_iter().collect());
        assert!(seed_areas.len() < graph.nodes.len());
        let (count, retained) = area_summary(&graph, &(0..20_000).collect::<Vec<_>>(), &seed_areas);
        assert_eq!(count, 20_000);
        assert_eq!(retained, seed_areas);
        assert!(retained.len() <= seed_areas.len());
    }

    #[test]
    fn retained_steps_use_a_right_sized_allocation() {
        let walk = Walk {
            visited: (0..80_000).collect(),
            origins: vec![0],
            depth: 10,
            area_count: 0,
            areas: Default::default(),
            label_stem: None,
            full_len: 80_000,
        };
        let limits = Limits {
            max_steps_listed: 50,
            max_retained_steps: 50,
            ..Limits::default()
        };
        let mut retained = RetainedWalks::default();
        let mut truncation = Default::default();
        retained.admit([0; 32], 0, walk, limits, &mut truncation);

        let steps = &retained.keyed[0].1.visited;
        assert_eq!(steps.len(), 50);
        assert!(
            steps.capacity() <= 50,
            "retained capacity: {}",
            steps.capacity()
        );
    }

    #[test]
    fn duplicate_walks_fold_after_the_retention_budget_is_full() {
        let walk = |seed| Walk {
            visited: vec![10, 11],
            origins: vec![seed],
            depth: 1,
            area_count: 0,
            areas: Default::default(),
            label_stem: None,
            full_len: 2,
        };
        let limits = Limits {
            max_steps_listed: 2,
            max_retained_steps: 2,
            ..Limits::default()
        };
        let mut retained = RetainedWalks::default();
        let mut truncation = Default::default();

        retained.admit([0; 32], 0, walk(0), limits, &mut truncation);
        retained.admit([0; 32], 1, walk(1), limits, &mut truncation);
        assert_eq!(retained.steps, 2);
        assert_eq!(retained.keyed[0].0, [0, 1]);
        assert_eq!(retained.keyed[0].1.origins, [0, 1]);
        assert_eq!(truncation.dropped_retained, 0);

        let mut distinct = walk(2);
        distinct.visited.extend(12..350);
        distinct.full_len = 340;
        retained.admit([1; 32], 2, distinct, limits, &mut truncation);
        assert_eq!(retained.keyed.len(), 1);
        assert_eq!(truncation.dropped_retained, 340);
    }

    #[test]
    fn retention_limit_rejects_steps_that_would_cross_the_global_cap() {
        let limits = Limits {
            max_retained_steps: 10_000,
            ..Limits::default()
        };
        assert!(!exceeds_retention_limit(9_990, 10, limits));
        assert!(exceeds_retention_limit(9_990, 11, limits));
    }

    #[test]
    fn candidate_freshness_covers_callees_past_the_walk_branching_cap() {
        let mut nodes = vec![Node {
            graph_node: 0,
            name: "Root".to_string(),
            path: "root.go".into(),
            line: 1,
            kind: "function".into(),
            area: 0,
            exported: false,
            test: false,
        }];
        nodes.extend((0..6).map(|i| Node {
            graph_node: i + 1,
            name: format!("Leaf{i}"),
            path: format!("leaf{i}.go").into(),
            line: 1,
            kind: "function".into(),
            area: 0,
            exported: false,
            test: false,
        }));
        let graph = Graph {
            nodes,
            off: vec![0, 6, 6, 6, 6, 6, 6, 6],
            dst: (1..=6).collect(),
            callers_off: vec![0, 0, 1, 2, 3, 4, 5, 6],
            callers_dst: vec![0; 6],
            callees: vec![6, 0, 0, 0, 0, 0, 0],
            callers: vec![0, 1, 1, 1, 1, 1, 1],
            admitted: 0,
            unclassified: 0,
            exported: 0,
        };
        let (_, _, paths, _) = rank_seeds(&graph, Limits::default());
        for i in 0..6 {
            assert!(paths.iter().any(|path| path == &format!("leaf{i}.go")));
        }
    }

    #[test]
    fn scored_candidates_contribute_their_own_path_before_the_seed_cut() {
        let node = |name: &str, path: &str| Node {
            graph_node: 0,
            name: name.to_string(),
            path: path.into(),
            line: 1,
            kind: "function".into(),
            area: 0,
            exported: false,
            test: false,
        };
        let graph = Graph {
            nodes: vec![
                node("Candidate", "candidate.go"),
                node("Target", "target.go"),
                node("Top", "top.go"),
                node("LeafA", "leaf-a.go"),
                node("LeafB", "leaf-b.go"),
                node("LeafC", "leaf-c.go"),
                node("LeafD", "leaf-d.go"),
            ],
            off: vec![0, 1, 1, 5, 5, 5, 5, 5],
            dst: vec![1, 3, 4, 5, 6],
            callers_off: vec![0, 0, 1, 1, 2, 3, 4, 5],
            callers_dst: vec![0, 2, 2, 2, 2],
            callees: vec![1, 0, 4, 0, 0, 0, 0],
            callers: vec![0, 1, 0, 1, 1, 1, 1],
            admitted: 0,
            unclassified: 0,
            exported: 0,
        };

        let limits = Limits {
            max_candidates: 1,
            ..Limits::default()
        };

        let (ranked, _, paths, truncation) = rank_seeds(&graph, limits);

        assert_eq!(ranked, vec![2]);
        assert_eq!(truncation.dropped_candidates, 1);
        assert!(paths.iter().any(|path| path == "candidate.go"));
    }
}
