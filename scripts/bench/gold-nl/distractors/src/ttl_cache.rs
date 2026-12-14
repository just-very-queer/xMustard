use std::collections::HashMap;
use std::time::{Duration, Instant};

/// A cache whose entries expire after a fixed time to live.
pub struct TtlCache {
    entries: HashMap<String, Instant>,
    ttl: Duration,
}

impl TtlCache {
    /// Remove every entry older than the time to live.
    pub fn expire_stale(&mut self, now: Instant) -> usize {
        let before = self.entries.len();
        let ttl = self.ttl;
        self.entries.retain(|_, at| now.duration_since(*at) < ttl);
        before - self.entries.len()
    }
}
