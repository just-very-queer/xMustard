pub fn clamp(n: i64) -> i64 {
    if n < 0 {
        0
    } else {
        n
    }
}

pub fn sum_all(xs: &[i64]) -> i64 {
    clamp(xs.iter().sum())
}
