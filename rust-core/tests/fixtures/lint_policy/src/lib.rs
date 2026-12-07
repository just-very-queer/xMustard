//! Fixture for WS-N28: one exhaustive enum, one exhaustive struct, and one
//! `#[non_exhaustive]` pair. Clippy must warn on the first two and stay quiet on
//! the second two, under the `[lints.clippy]` table copied from the real manifest.
//!
//! An exhaustive enum is a promise to every client that `match`es it: a new variant
//! is then a compile error in some other crate. The fixture stands in for a filter
//! operator or a protocol variant so the warning is demonstrated on the class of
//! types the plan names.

pub enum FilterOperator {
    Eq,
    Ne,
    In,
    Nin,
}

pub struct FilterSpec {
    pub operator: FilterOperator,
    pub value: String,
}

#[non_exhaustive]
pub enum AcknowledgedOperator {
    Eq,
}

#[non_exhaustive]
pub struct AcknowledgedSpec {
    pub operator: AcknowledgedOperator,
}

/// The exhaustive match the lint exists to prevent breaking: a new `FilterOperator`
/// variant does not compile here until this arm list is revisited.
pub fn name(operator: FilterOperator) -> &'static str {
    match operator {
        FilterOperator::Eq => "eq",
        FilterOperator::Ne => "ne",
        FilterOperator::In => "in",
        FilterOperator::Nin => "nin",
    }
}
