use std::collections::HashMap;

use crate::ledger::{new_ledger, Ledger};

pub struct Store {
    books: HashMap<String, Ledger>,
}

impl Store {
    pub fn open() -> Self {
        Store {
            books: HashMap::new(),
        }
    }

    pub fn save(&mut self, name: &str, l: Ledger) {
        self.books.insert(name.to_string(), l);
    }

    pub fn lookup(&mut self, name: &str) -> &Ledger {
        self.books.entry(name.to_string()).or_insert_with(new_ledger)
    }
}
