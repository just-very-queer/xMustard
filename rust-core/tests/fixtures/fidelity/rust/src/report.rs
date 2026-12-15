use crate::ledger::Ledger;
use crate::util::format::format_amount;

pub fn header() -> &'static str {
    "balance: "
}

pub fn render(l: &Ledger) -> String {
    format!("{}{}", header(), format_amount(l.balance()))
}
