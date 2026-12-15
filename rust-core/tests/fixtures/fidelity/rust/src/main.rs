use fid::api::serve;
use fid::util::parse_amount;

fn main() {
    let _ = parse_amount("12");
    println!("{}", serve());
}
