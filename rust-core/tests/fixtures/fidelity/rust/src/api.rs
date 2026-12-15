pub use crate::ledger::Ledger as Book;
use crate::report::render;
use crate::store::Store;

pub fn serve() -> String {
    let mut s = Store::open();
    render(s.lookup("default"))
}
