// cx cyclo=1 cog=0 nest=0
pub fn plain(a: i32) -> i32 {
    a + 1
}

// cx cyclo=4 cog=6 nest=3
pub fn nested(xs: &[i32]) -> i32 {
    let mut n = 0;
    for x in xs {
        if *x > 0 {
            let mut i = 0;
            while i < *x {
                n += i;
                i += 1;
            }
        }
    }
    n
}

// cx cyclo=4 cog=4 nest=1
pub fn grade(n: i32) -> &'static str {
    if n > 90 {
        "a"
    } else if n > 80 {
        "b"
    } else if n > 70 {
        "c"
    } else {
        "d"
    }
}

// cx cyclo=5 cog=4 nest=1
pub fn logic(a: bool, b: bool, c: bool, d: bool) -> bool {
    if a && b || c && d {
        return true;
    }
    false
}

// cx cyclo=3 cog=1 nest=1
pub fn kind(n: i32) -> &'static str {
    match n {
        1 => "one",
        2 => "two",
        _ => "many",
    }
}

// cx cyclo=2 cog=2 nest=1
pub fn fact(n: u64) -> u64 {
    if n <= 1 {
        return 1;
    }
    n * fact(n - 1)
}

// cx cyclo=4 cog=7 nest=3
pub fn find(grid: &[Vec<i32>]) -> bool {
    'outer: for row in grid {
        for v in row {
            if *v < 0 {
                break 'outer;
            }
        }
    }
    false
}

// cx cyclo=2 cog=1 nest=1
pub fn outer(xs: &[i32]) -> i32 {
    // cx cyclo=3 cog=3 nest=2
    fn inner(mut x: i32) -> i32 {
        if x > 0 {
            while x > 10 {
                x -= 1;
            }
        }
        x
    }
    if xs.is_empty() {
        return 0;
    }
    inner(xs[0])
}

// cx cyclo=2 cog=3 nest=2
pub fn each(xs: &[i32]) -> usize {
    xs.iter().filter(|x| if **x > 0 { true } else { false }).count()
}

pub struct Tree;

impl Tree {
    // cx cyclo=2 cog=2 nest=1
    pub fn depth(&self, n: u32) -> u32 {
        if n == 0 {
            return 0;
        }
        self.depth(n - 1)
    }

    // cx cyclo=3 cog=3 nest=2
    pub fn first(&self, xs: &[Option<u32>]) -> u32 {
        loop {
            if let Some(Some(x)) = xs.first() {
                return *x;
            }
            break;
        }
        0
    }
}

pub trait Shape {
    fn area(&self) -> f64;
}
