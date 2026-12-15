// `super` is the parent module `geo`, not this module
use super::origin as base;

pub fn flat_origin() -> u8 {
    super::origin() + base()
}
