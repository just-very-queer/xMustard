// a path inside an inline module names the module it reaches, which may be an inline
// module of this file, and a module path (`super::f`, `self::f`) is never the receiver
pub fn len(n: usize) -> usize {
    n + 1
}

pub fn setup() -> u8 {
    1
}

pub fn new() -> u8 {
    0
}

pub mod imp {
    pub struct Foo;

    impl Foo {
        // delegates to the file-level `len`, not to itself
        pub fn len(&self) -> usize {
            super::len(3)
        }
    }
}

pub mod builder {
    pub fn new() -> u8 {
        5
    }

    #[cfg(test)]
    mod tests {
        use super::new;

        fn setup() -> u8 {
            3
        }

        #[test]
        fn t() {
            let total = super::new() + self::setup();
            assert_eq!(total, 8);
        }

        fn file_setup() -> u8 {
            super::super::setup()
        }
    }
}
