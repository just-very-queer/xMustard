//! The integration tests' small deterministic generator (xorshift64*), shared by the
//! Git index reader's fuzz (`gitindex_golden.rs`) and the index fidelity oracle
//! (`index_fidelity.rs`). A zero state stays zero, so seeds must be non-zero.

pub struct Rng(pub u64);

impl Rng {
    pub fn next(&mut self) -> u64 {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        self.0.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }

    pub fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
        &items[(self.next() % items.len() as u64) as usize]
    }
}
