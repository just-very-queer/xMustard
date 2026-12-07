//! One index-status payload (WS-N20): file, chunk and symbol counts read from the
//! generation that answers, with `{provenance, generation, observed_at}`.
//!
//! The counts and the generation come from ONE generation's own stored coverage, so a
//! resident snapshot is never reported next to a newer store as if the two agreed.
//! Three provenances exist:
//!
//! - `live`: a one-shot read opened the store's current generation for this call;
//! - `snapshot`: the resident service answered from an in-memory snapshot, which may
//!   trail the store (a refresh that failed or has not landed yet) — its counts are
//!   that snapshot's own, never a newer store's;
//! - `advisory`: no readable index answered (none, a corrupt or refused one), so a
//!   count is `null` — unknown, never zero. A count of zero is a fact about a
//!   generation that was read, and only such a generation can report one.
//!
//! `observed_at` is when the call that produced the payload read the index, for every
//! provenance. It is not the instant a `snapshot` generation was loaded: a resident
//! snapshot answers long after it was opened, so a caller must read it as "this is when
//! the answering call looked", and the generation (not the timestamp) says which index
//! state the counts describe. It appears in every payload, the advisory case included:
//! it says when the absence was observed.

use serde_json::{Value, json};

use super::reader::{Opened, StatusCounts};

/// `live`, `snapshot` or `advisory`: the source the counts came from.
pub const LIVE: &str = "live";
pub const SNAPSHOT: &str = "snapshot";
pub const ADVISORY: &str = "advisory";

fn observed_at() -> String {
    chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

/// The advisory payload: unknown counts, no generation, and when the absence was seen.
pub fn advisory() -> Value {
    payload(ADVISORY, None, None)
}

/// One payload. `counts` is None when the answering generation's counts were not
/// readable: every count is then `null` on the wire, never `0`.
pub fn payload(
    provenance: &'static str,
    generation: Option<i64>,
    counts: Option<&StatusCounts>,
) -> Value {
    let n = |get: &dyn Fn(&StatusCounts) -> usize| -> Value {
        counts.map_or(Value::Null, |c| json!(get(c)))
    };
    json!({
        "provenance": provenance,
        "generation": generation.map_or(Value::Null, |g| json!(g)),
        "observed_at": observed_at(),
        "files": n(&|c| c.indexed_files),
        "eligible_files": n(&|c| c.eligible_files),
        "chunks": n(&|c| c.chunks),
        "symbols": n(&|c| c.symbols),
        "references": n(&|c| c.references),
        "edges": n(&|c| c.edges),
        "complete": counts.map_or(Value::Null, |c| json!(c.complete)),
    })
}

/// The payload for one opened generation, with the provenance of the read that opened
/// it: the resident service's snapshot or a one-shot store read.
pub fn for_opened(opened: &Opened) -> Value {
    let provenance = match opened.source {
        "resident_index" => SNAPSHOT,
        _ => LIVE,
    };
    // the snapshot's own counts: the generation it holds, not whatever a later update
    // wrote to the same store file since
    payload(
        provenance,
        Some(opened.snapshot.generation),
        opened.snapshot.status.as_ref(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn counts(indexed: usize, chunks: usize, symbols: usize) -> StatusCounts {
        StatusCounts {
            eligible_files: indexed,
            indexed_files: indexed,
            chunks,
            symbols,
            references: symbols * 2,
            edges: symbols * 3,
            complete: true,
        }
    }

    // Absent and empty are different answers: an advisory payload has no generation
    // and null counts, while an empty populated generation reports honest zeros.
    #[test]
    fn advisory_is_unknown_and_never_zero() {
        let v = advisory();
        assert_eq!(v["provenance"], ADVISORY);
        assert!(v["generation"].is_null());
        assert!(v["observed_at"].as_str().is_some_and(|s| s.ends_with('Z')));
        for k in [
            "files",
            "eligible_files",
            "chunks",
            "symbols",
            "references",
            "edges",
            "complete",
        ] {
            assert!(v[k].is_null(), "{k} must be null, not 0: {v}");
        }
    }

    #[test]
    fn an_empty_generation_reports_zero_and_its_own_counts() {
        let v = payload(LIVE, Some(7), Some(&counts(0, 0, 0)));
        assert_eq!(v["provenance"], LIVE);
        assert_eq!(v["generation"], 7);
        for k in ["files", "chunks", "symbols"] {
            assert_eq!(v[k], 0, "{k}: {v}");
        }
        assert_eq!(v["complete"], true);
        // a populated generation reports its own numbers, never a zero default
        let populated = payload(SNAPSHOT, Some(8), Some(&counts(12, 40, 90)));
        assert_eq!(populated["provenance"], SNAPSHOT);
        assert_eq!(populated["generation"], 8);
        assert_eq!(populated["files"], 12);
        assert_eq!(populated["chunks"], 40);
        assert_eq!(populated["symbols"], 90);
    }

    // A generation whose counts could not be read is unknown, even though the
    // generation number is known: the counts must never fall back to zero.
    #[test]
    fn unreadable_counts_keep_the_generation_and_null_the_counts() {
        let v = payload(LIVE, Some(3), None);
        assert_eq!(v["generation"], 3);
        for k in ["files", "chunks", "symbols"] {
            assert!(v[k].is_null(), "{k}: {v}");
        }
        assert!(v["complete"].is_null());
    }
}
