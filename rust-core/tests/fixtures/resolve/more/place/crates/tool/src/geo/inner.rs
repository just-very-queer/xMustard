// inside an inline `mod tests`, `super` is this file's module `geo::inner`, not `geo`
fn helper() -> u8 {
    1
}

pub fn inner_entry() -> u8 {
    self::helper()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn t() {
        let total = super::helper() + helper() + super::super::origin();
        assert_eq!(total, 2);
    }
}
