pub fn made() -> u8 {
    2
}

// mounted as `gen` by the crate root (`#[path]`): `super` is the crate root, not
// `generated`
pub fn made_area() -> u8 {
    super::shapes::area()
}
