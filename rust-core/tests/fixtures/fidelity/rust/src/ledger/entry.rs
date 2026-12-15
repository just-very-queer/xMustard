pub struct Entry {
    pub amount: i64,
    pub fee: i64,
}

pub fn total(e: &Entry) -> i64 {
    e.amount + e.fee
}
