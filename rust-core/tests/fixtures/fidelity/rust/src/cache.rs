use crate::store::Store;

pub fn warm(s: &mut Store) -> bool {
    crate::audit::audit(s.lookup("default"))
}
