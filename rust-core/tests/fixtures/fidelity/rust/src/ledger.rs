pub mod entry;

use self::entry::{total, Entry};

pub struct Ledger {
    entries: Vec<Entry>,
}

impl Ledger {
    pub fn new() -> Self {
        Ledger { entries: Vec::new() }
    }

    pub fn add(&mut self, e: Entry) {
        self.entries.push(e);
    }

    pub fn balance(&self) -> i64 {
        self.entries.iter().map(total).sum()
    }
}

pub fn new_ledger() -> Ledger {
    Ledger::new()
}
