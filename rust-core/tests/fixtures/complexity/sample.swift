class Sample {
    // cx cyclo=1 cog=0 nest=0
    func plain(_ a: Int) -> Int {
        return a + 1
    }

    // cx cyclo=4 cog=6 nest=3
    func nested(_ xs: [Int]) -> Int {
        var n = 0
        for x in xs {
            if x > 0 {
                while n < x {
                    n += 1
                }
            }
        }
        return n
    }

    // cx cyclo=4 cog=4 nest=1
    func grade(_ n: Int) -> String {
        if n > 90 {
            return "a"
        } else if n > 80 {
            return "b"
        } else if n > 70 {
            return "c"
        } else {
            return "d"
        }
    }

    // cx cyclo=5 cog=4 nest=1
    func logic(_ a: Bool, _ b: Bool, _ c: Bool, _ d: Bool) -> Bool {
        if a && b || c && d {
            return true
        }
        return false
    }

    // cx cyclo=3 cog=1 nest=1
    func kind(_ n: Int) -> String {
        switch n {
        case 1:
            return "one"
        case 2:
            return "two"
        default:
            return "many"
        }
    }

    // cx cyclo=2 cog=2 nest=1
    func fact(_ n: Int) -> Int {
        if n <= 1 {
            return 1
        }
        return n * fact(n - 1)
    }

    // cx cyclo=2 cog=1 nest=1
    func check(_ n: Int?) -> Int {
        guard let v = n else {
            return 0
        }
        return v
    }

    // cx cyclo=3 cog=3 nest=2
    func sign(_ n: Int) -> Int {
        return n < 0 ? -1 : (n > 0 ? 1 : 0)
    }
}
