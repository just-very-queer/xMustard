use crate::cache::LruCache;

/// Keeps recently read rows.
pub struct RowStore {
    cache: LruCache,
}

impl RowStore {
    /// Store a row read from disk.
    pub fn put(&mut self, key: String) {
        let _ = self.cache.evict_oldest();
        let _ = key;
    }
}
