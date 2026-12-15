use super::math::clamp;

pub fn parse_amount(s: &str) -> i64 {
    clamp(s.parse().unwrap_or(0))
}
