use crate::ledger::Ledger;

pub fn audit(l: &Ledger) -> bool {
    l.balance() >= 0
}
