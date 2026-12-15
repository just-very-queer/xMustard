pub mod shapes;
#[path = "generated/gen_impl.rs"]
pub mod gen;

pub fn core_fn() -> u8 {
    gen::made()
}
