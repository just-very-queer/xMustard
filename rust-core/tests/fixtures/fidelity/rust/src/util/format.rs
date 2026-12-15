pub fn format_amount(n: i64) -> String {
    format!("{}.{}", n / 100, pad(n % 100))
}

fn pad(n: i64) -> String {
    if n < 10 {
        format!("0{n}")
    } else {
        format!("{n}")
    }
}
