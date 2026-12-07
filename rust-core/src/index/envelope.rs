//! The freshness envelope (PAR-FRESH-05) that search, explain and impact carry: the
//! commit the index reflects, where `HEAD` is now and how the two relate, which result
//! paths changed on disk since they were indexed, the index version and snapshot
//! generation, how old the observation is, and the watcher state.
//!
//! The commit relation costs one or two Git children. The resident service caches it
//! per index for [`TTL`] and recomputes it early when the store's files change (an
//! update commits); concurrent readers of one index share one computation. While the
//! root's watcher is `ok` the relation is kept past the TTL until the watcher sees a
//! Git state change (HEAD, the Git index, refs), so queries spawn no Git (WS-15). Git runs
//! with a [`GIT_TIMEOUT`]; a failure or timeout makes the status `unknown`, never an
//! error (fail open). The dirty-path check reads no Git state: it compares each result
//! path's current size and mtime with the stat the index recorded.
//!
//! Every result path is compared, however many the caller names: a path that shaped the
//! answer but sat past an arbitrary cut would otherwise leave the answer claiming to be
//! current. Only the dirty *list* is bounded ([`MAX_DIRTY_PATHS`]), because a caller
//! reads names it can act on; past it the envelope says how many paths it compared and
//! how many dirty paths it did not name, and sets `dirty_paths_complete` to false. The
//! directory the paths live in is bounded by the index envelope (at most `max_files`
//! indexed files), so the comparison stays a few thousand `lstat`s at worst.

use std::path::Path;
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};

use crate::indexcache::run_git_bounded;

/// How long a commit relation is reused while the store is unchanged.
pub const TTL: Duration = Duration::from_secs(2);
/// Bound on each Git child of the relation (fail open past it).
pub const GIT_TIMEOUT: Duration = Duration::from_secs(5);
/// Result paths whose names the dirty list may print.
///
/// A listing bound, not a check bound: [`Freshness::check_paths`] compares every result
/// path it is given, so a dirty dependency past this many paths still marks the answer
/// stale — it just is not named one by one. Past this the envelope reports
/// `dirty_paths_checked` and `dirty_paths_omitted`, and `dirty_paths_complete` is false.
pub const MAX_DIRTY_PATHS: usize = 50;

/// How the indexed commit relates to `HEAD`.
///
/// `Regressed` is the rollback case WS-N2 separates from `Diverged`: the index reflects
/// a commit that `HEAD` no longer reaches because `HEAD` moved back to one of its
/// ancestors. The serialized envelope keeps the legacy vocabulary in `status` (where
/// `Regressed` folds to `diverged`, so an exhaustive client of the old field sees no new
/// value) and names it in `status_v2` (OQ-N2, decided 2026-12-06).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Status {
    /// `HEAD` is the indexed commit.
    Current,
    /// The indexed commit is an ancestor of `HEAD`, `behind_by` commits back.
    Behind,
    /// The indexed commit is ahead of `HEAD` and `HEAD` is one of its ancestors (the
    /// working branch moved back past the indexed commit).
    #[serde(rename = "diverged")]
    Regressed,
    /// Neither contains the other.
    Diverged,
    /// Git failed, timed out, or no commit is recorded.
    Unknown,
}

impl Status {
    /// The versioned vocabulary (`status_v2`): the same words as the legacy field, plus
    /// `regressed`, which the legacy field folds into `diverged`.
    pub fn versioned(self) -> &'static str {
        match self {
            Status::Current => "current",
            Status::Behind => "behind",
            Status::Regressed => "regressed",
            Status::Diverged => "diverged",
            Status::Unknown => "unknown",
        }
    }

    /// The relation implied by one `rev-list --left-right --count indexed...head`:
    /// commits only in the indexed commit, then commits only in `HEAD`.
    fn classify(left: u64, right: u64) -> (Status, Option<u64>) {
        match (left, right) {
            (0, 0) => (Status::Current, None),
            (0, n) => (Status::Behind, Some(n)),
            (_, 0) => (Status::Regressed, None),
            _ => (Status::Diverged, None),
        }
    }
}

/// The indexed commit's relation to `HEAD`, observed at `at`.
#[derive(Debug, Clone)]
pub struct Relation {
    pub indexed_commit: String,
    pub head: String,
    pub status: Status,
    pub behind_by: Option<u64>,
    pub at: Instant,
    /// The watcher's Git state epoch when this was observed; None when no watcher
    /// vouched for the root then.
    pub git_epoch: Option<u64>,
}

impl Relation {
    /// Whether this observation still stands: younger than `TTL`, or the root's
    /// watcher has seen no Git state change since it was taken.
    pub fn fresh(&self, root: &Path) -> bool {
        self.at.elapsed() < TTL
            || self
                .git_epoch
                .is_some_and(|e| super::watch::git_epoch(root) == Some(e))
    }
}

fn git_line(root: &Path, args: &[&str]) -> Option<String> {
    let out = run_git_bounded(root, args, 4 << 10, GIT_TIMEOUT).ok()?;
    Some(String::from_utf8_lossy(&out).trim().to_string())
}

/// Relate the indexed commit to the current `HEAD` of `root`.
pub fn relate(root: &Path, indexed_commit: &str) -> Relation {
    // read before Git runs, so a HEAD move during the call invalidates the result
    let git_epoch = super::watch::git_epoch(root);
    let head = git_line(root, &["rev-parse", "-q", "--verify", "HEAD"]);
    let (status, behind_by) = match head.as_deref() {
        None | Some("") if indexed_commit.is_empty() => (Status::Current, None), // both unborn
        None | Some("") => (Status::Unknown, None),
        Some(_) if indexed_commit.is_empty() => (Status::Unknown, None),
        Some(h) if h == indexed_commit => (Status::Current, None),
        Some(h) => ahead_behind(root, indexed_commit, h),
    };
    Relation {
        indexed_commit: indexed_commit.to_string(),
        head: head.unwrap_or_default(),
        status,
        behind_by,
        at: Instant::now(),
        git_epoch,
    }
}

/// `git rev-list --left-right --count indexed...head`: commits only in the indexed
/// commit (left) and only in `HEAD` (right). One count answers all four relations:
/// `(0,n)` is behind, `(n,0)` is regressed (the index is ahead of a `HEAD` that is its
/// ancestor), `(n,m)` with both positive is diverged, and `(0,0)` says the two commits
/// are the same (reachable only if `HEAD` moved while the relation was read).
fn ahead_behind(root: &Path, indexed: &str, head: &str) -> (Status, Option<u64>) {
    let range = format!("{indexed}...{head}");
    let counts = git_line(root, &["rev-list", "--left-right", "--count", &range]).and_then(|l| {
        let mut it = l.split_whitespace().map(|n| n.parse::<u64>().ok());
        Some((it.next()??, it.next()??))
    });
    match counts {
        Some((left, right)) => Status::classify(left, right),
        None => (Status::Unknown, None),
    }
}

/// The envelope attached to one result.
#[derive(Debug, Clone, Serialize)]
pub struct Freshness {
    /// `resident_index` (the serve process's snapshot), `index` (a one-shot read of the
    /// graph segment) or `legacy_graph` (no index: the per-call symbol graph).
    pub source: &'static str,
    pub indexed_commit: String,
    pub head: String,
    /// The legacy vocabulary: `current`, `behind`, `diverged` or `unknown`. A
    /// `Regressed` relation serializes as `diverged` here, so an exhaustive client of
    /// this field sees no value it did not know (OQ-N2 keeps the old field).
    pub status: Status,
    /// The versioned vocabulary: the four legacy words plus `regressed`. A reader that
    /// wants the rollback case reads this field; `status` keeps its old meaning.
    pub status_v2: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub behind_by: Option<u64>,
    /// Result paths whose size or mtime differs from what the index recorded (edited
    /// or deleted since indexing): their facts may be stale. Every result path is
    /// compared; at most [`MAX_DIRTY_PATHS`] dirty paths are named here, and the rest are
    /// counted in `dirty_paths_omitted`.
    pub dirty_paths_touching_result: Vec<String>,
    /// Distinct result paths compared against the index's recorded stat. This is the
    /// whole input, not a prefix: a path past the named list is still compared.
    #[serde(skip_serializing_if = "is_zero")]
    pub dirty_paths_checked: usize,
    /// Dirty result paths [`dirty_paths_touching_result`] does not name, because the
    /// list holds [`MAX_DIRTY_PATHS`]. A non-zero count means the answer is stale even if
    /// no named path is.
    #[serde(skip_serializing_if = "is_zero")]
    pub dirty_paths_omitted: usize,
    /// False when the named list is not the whole dirty set: every result path was
    /// compared, but some dirty path is only counted, not named. Always present, so an
    /// empty `dirty_paths_touching_result` can never be read as current without it.
    pub dirty_paths_complete: bool,
    /// More dirty result paths than [`MAX_DIRTY_PATHS`]; the same fact as
    /// `dirty_paths_complete: false`, kept so a reader of the older field is not misled.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub dirty_paths_truncated: bool,
    pub index_version: String,
    /// The index generation of the snapshot that answered; it grows with every
    /// update, and the resident service swaps snapshots when it changes.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snapshot_generation: Option<i64>,
    /// Age of the commit observation.
    pub identity_age_ms: u64,
    /// The root's watcher in this process (`ok`, `overflow`, `degraded` or `absent`;
    /// see `index::watch::WatcherState`).
    pub watcher_state: &'static str,
    /// The work of the index run that produced the answering generation (PAR-FRESH-04);
    /// absent when the legacy graph answered.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub refresh: Option<RefreshCounters>,
}

/// What the last index run (build or update) did, from its stored counters.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct RefreshCounters {
    /// Files parsed and extracted.
    pub reparsed: usize,
    /// Files whose outgoing edges were recomputed.
    pub reresolved: usize,
    /// The write set crossed the escalation gate and the run rebuilt the index whole.
    pub escalated: bool,
}

/// Whether a count of zero, which the envelope leaves out of its wire form.
fn is_zero(n: &usize) -> bool {
    *n == 0
}

impl Freshness {
    pub fn from_relation(
        source: &'static str,
        root: &Path,
        rel: &Relation,
        index_version: String,
        generation: Option<i64>,
    ) -> Self {
        Freshness {
            source,
            indexed_commit: rel.indexed_commit.clone(),
            head: rel.head.clone(),
            status: rel.status,
            status_v2: rel.status.versioned(),
            behind_by: rel.behind_by,
            dirty_paths_touching_result: Vec::new(),
            dirty_paths_checked: 0,
            dirty_paths_omitted: 0,
            dirty_paths_complete: true,
            dirty_paths_truncated: false,
            index_version,
            snapshot_generation: generation,
            identity_age_ms: rel.at.elapsed().as_millis() as u64,
            watcher_state: super::watch::state_of(root).as_str(),
            refresh: None,
        }
    }

    /// Mark the result paths whose stat differs from the indexed one. `indexed` gives a
    /// path's recorded `(size, mtime_ns)`, or None when the index has no row for it.
    ///
    /// EVERY distinct path is compared, however many the caller names: a path that
    /// shaped the answer must never be skipped just because it sorted late. Only the
    /// dirty list is bounded, at [`MAX_DIRTY_PATHS`] names; past it the rest are counted
    /// in `dirty_paths_omitted` and `dirty_paths_complete` is false, so an empty (or
    /// short) list is never read as "current". Every path comes from an indexed answer,
    /// so the set is already bounded by the index's `max_files`.
    pub fn check_paths<'a>(
        &mut self,
        root: &Path,
        paths: impl IntoIterator<Item = &'a str>,
        indexed: impl Fn(&str) -> Option<(u64, i64)>,
    ) {
        let mut seen = std::collections::BTreeSet::new();
        let mut dirty = 0usize;
        for p in paths {
            if !seen.insert(p) {
                continue;
            }
            let Some(recorded) = indexed(p) else { continue };
            crate::passcount::note(crate::passcount::Pass::FilesStatted, 1);
            self.dirty_paths_checked += 1;
            let now = std::fs::symlink_metadata(root.join(p)).ok().map(|m| {
                let k = super::scan::StatKey::of(&m);
                (k.size, k.mtime_ns)
            });
            if now != Some(recorded) {
                dirty += 1;
                if self.dirty_paths_touching_result.len() < MAX_DIRTY_PATHS {
                    self.dirty_paths_touching_result.push(p.to_string());
                }
            }
        }
        self.dirty_paths_omitted = dirty.saturating_sub(self.dirty_paths_touching_result.len());
        if self.dirty_paths_omitted > 0 {
            self.dirty_paths_truncated = true;
            self.dirty_paths_complete = false;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A freshness envelope with only the dirty fields under test populated; the commit
    /// relation is not what these tests are about.
    fn envelope() -> Freshness {
        let rel = Relation {
            indexed_commit: String::new(),
            head: String::new(),
            status: Status::Current,
            behind_by: None,
            at: Instant::now(),
            git_epoch: None,
        };
        Freshness::from_relation("index", Path::new("."), &rel, "schema-test".into(), Some(1))
    }

    fn recorded_ok(_: &str) -> Option<(u64, i64)> {
        Some((0, 0))
    }

    /// Write `rel` under `root`, creating its parents; the check stats the file, so it has
    /// to exist.
    fn plant(root: &Path, rel: &str) -> std::path::PathBuf {
        let p = root.join(rel);
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(&p, b"x").unwrap();
        p
    }

    /// The first 50 de-duplicated paths were once all the check looked at. The 51st path
    /// is the finding: a dependency there shaped the answer but could never be named, so
    /// editing it left the answer claiming `current`. Every path is compared now, so a
    /// dirty 51st path is named; a clean run counts all 51 and stays complete.
    #[test]
    fn the_fifty_first_path_is_compared_and_named_when_dirty() {
        let dir = tempfile::TempDir::new().unwrap();
        let paths: Vec<String> = (0..51).map(|i| format!("pkg/f{i:02}.go")).collect();
        for rel in &paths {
            plant(dir.path(), rel);
        }
        // The index recorded each path's real stat except the last one, whose recorded
        // size is a byte off. So the 51st path is the sole dirty one.
        let mut f = envelope();
        f.check_paths(dir.path(), paths.iter().map(String::as_str), |p| {
            let m = std::fs::symlink_metadata(dir.path().join(p)).unwrap();
            let k = super::super::scan::StatKey::of(&m);
            let size = if p == paths[50] { k.size + 1 } else { k.size };
            Some((size, k.mtime_ns))
        });
        assert_eq!(
            f.dirty_paths_checked, 51,
            "every path is statted, not the first 50"
        );
        assert_eq!(
            f.dirty_paths_touching_result,
            vec!["pkg/f50.go".to_string()],
            "the 51st path is named, which the old prefix bound could not do"
        );
        assert!(f.dirty_paths_complete, "every path was compared");
        assert_eq!(f.dirty_paths_omitted, 0);
        assert!(!f.dirty_paths_truncated);
    }

    /// A path that exists on disk with a matching stat is clean; a path whose stat differs
    /// is named. The bound is on NAMES only: with more than [`MAX_DIRTY_PATHS`] dirty paths
    /// the list holds the first 50, the rest are counted, and completeness says so.
    #[test]
    fn more_than_fifty_dirty_paths_are_counted_not_silently_dropped() {
        let dir = tempfile::TempDir::new().unwrap();
        let total = MAX_DIRTY_PATHS + 3;
        let mut paths = Vec::new();
        for i in 0..total {
            let rel = format!("pkg/f{i:02}.go");
            plant(dir.path(), &rel);
            paths.push(rel);
        }
        let mut f = envelope();
        // The index recorded stat (0, 0): every file differs, so every path is dirty.
        f.check_paths(dir.path(), paths.iter().map(String::as_str), recorded_ok);
        assert_eq!(f.dirty_paths_checked, total, "every path is compared");
        assert_eq!(
            f.dirty_paths_touching_result.len(),
            MAX_DIRTY_PATHS,
            "the named list is bounded"
        );
        assert_eq!(f.dirty_paths_omitted, 3, "the rest are counted");
        assert!(f.dirty_paths_truncated, "the short list says it is short");
        assert!(
            !f.dirty_paths_complete,
            "the short list is not the whole set"
        );
    }

    /// Duplicates cost nothing and the count is distinct paths, so a result that names the
    /// same path from a seed and from a flow step checks it once.
    #[test]
    fn duplicate_paths_are_checked_once_and_bounded_by_names() {
        let dir = tempfile::TempDir::new().unwrap();
        let many: Vec<String> = (0..MAX_DIRTY_PATHS + 5)
            .map(|i| format!("pkg/f{i:02}.go"))
            .collect();
        for rel in &many {
            plant(dir.path(), rel);
        }
        let mut paths = many.clone();
        paths.extend(many.iter().cloned());
        let mut f = envelope();
        // Recorded size (0, 0) against real files: every distinct path is dirty.
        f.check_paths(dir.path(), paths.iter().map(String::as_str), recorded_ok);
        assert_eq!(
            f.dirty_paths_checked,
            MAX_DIRTY_PATHS + 5,
            "each distinct path is counted once: {f:?}"
        );
        assert_eq!(f.dirty_paths_touching_result.len(), MAX_DIRTY_PATHS);
        assert_eq!(f.dirty_paths_omitted, 5);
        assert!(!f.dirty_paths_complete);
    }

    /// A path with no recorded stat is not compared: the index never saw it, so it cannot
    /// be stale. It does not consume the named-list budget either.
    #[test]
    fn unindexed_paths_are_skipped_without_claiming_truncation() {
        let mut f = envelope();
        let paths: Vec<String> = (0..MAX_DIRTY_PATHS + 5)
            .map(|i| format!("new/f{i:02}.go"))
            .collect();
        f.check_paths(
            Path::new("/nonexistent-xmustard-root"),
            paths.iter().map(String::as_str),
            |_| None,
        );
        assert_eq!(f.dirty_paths_checked, 0);
        assert!(f.dirty_paths_touching_result.is_empty());
        assert!(
            f.dirty_paths_complete,
            "nothing was skipped that could be dirty"
        );
        assert!(!f.dirty_paths_truncated);
    }

    /// The serialized envelope always carries `dirty_paths_complete`, so a reader cannot
    /// mistake an empty list for a clean answer without it; the counts appear only when
    /// non-zero.
    #[test]
    fn the_wire_form_always_states_completeness() {
        let f = envelope();
        let v = serde_json::to_value(&f).unwrap();
        assert_eq!(v["dirty_paths_complete"], true);
        assert!(v.get("dirty_paths_checked").is_none());
        assert!(v.get("dirty_paths_omitted").is_none());
        assert!(v.get("dirty_paths_truncated").is_none());
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// One `rev-list --left-right --count indexed...head` answers every relation: the
    /// indexed commit alone (left), `HEAD` alone (right).
    #[test]
    fn one_count_separates_regressed_from_diverged() {
        assert_eq!(Status::classify(0, 0), (Status::Current, None));
        assert_eq!(Status::classify(0, 3), (Status::Behind, Some(3)));
        // HEAD is an ancestor of the indexed commit: the branch moved back
        assert_eq!(Status::classify(2, 0), (Status::Regressed, None));
        // neither is an ancestor of the other
        assert_eq!(Status::classify(2, 3), (Status::Diverged, None));
    }

    /// The legacy field keeps its four words and folds the rollback case into
    /// `diverged`; the versioned field adds `regressed` (OQ-N2).
    #[test]
    fn the_legacy_status_field_never_gains_a_new_word() {
        let rel = |status| Relation {
            indexed_commit: "b".into(),
            head: "a".into(),
            status,
            behind_by: None,
            at: Instant::now(),
            git_epoch: None,
        };
        for (status, legacy, versioned) in [
            (Status::Current, "current", "current"),
            (Status::Behind, "behind", "behind"),
            (Status::Diverged, "diverged", "diverged"),
            (Status::Regressed, "diverged", "regressed"),
            (Status::Unknown, "unknown", "unknown"),
        ] {
            let f =
                Freshness::from_relation("index", Path::new("."), &rel(status), "v".into(), None);
            let v = serde_json::to_value(&f).unwrap();
            assert_eq!(v["status"], legacy, "{status:?}");
            assert_eq!(v["status_v2"], versioned, "{status:?}");
        }
    }
}
