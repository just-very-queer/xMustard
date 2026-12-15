class Sample {
    // cx cyclo=1 cog=0 nest=0
    fun plain(a: Int): Int {
        return a + 1
    }

    // cx cyclo=4 cog=6 nest=3
    fun nested(xs: List<Int>): Int {
        var n = 0
        for (x in xs) {
            if (x > 0) {
                while (n < x) {
                    n++
                }
            }
        }
        return n
    }

    // cx cyclo=4 cog=4 nest=1
    fun grade(n: Int): String {
        if (n > 90) {
            return "a"
        } else if (n > 80) {
            return "b"
        } else if (n > 70) {
            return "c"
        } else {
            return "d"
        }
    }

    // cx cyclo=5 cog=4 nest=1
    fun logic(a: Boolean, b: Boolean, c: Boolean, d: Boolean): Boolean {
        if (a && b || c && d) {
            return true
        }
        return false
    }

    // cx cyclo=3 cog=1 nest=1
    fun kind(n: Int): String {
        return when (n) {
            1 -> "one"
            2 -> "two"
            else -> "many"
        }
    }

    // cx cyclo=2 cog=2 nest=1
    fun fact(n: Int): Int {
        if (n <= 1) {
            return 1
        }
        return n * fact(n - 1)
    }

    // cx cyclo=2 cog=1 nest=1
    fun safe(f: () -> Int): Int {
        try {
            return f()
        } catch (e: Exception) {
            return 0
        }
    }

    // a for loop's iterated expression is its header, at the loop's own level
    // cx cyclo=3 cog=3 nest=1
    fun pick(f: Boolean, xs: List<Int>, ys: List<Int>): Int {
        var n = 0
        for (x in if (f) xs else ys) {
            n += x
        }
        return n
    }

    // cx cyclo=3 cog=5 nest=3
    fun each(xs: List<Int>): Int {
        var n = 0
        xs.forEach { x ->
            for (i in 0 until x) {
                if (i % 2 == 0) {
                    n++
                }
            }
        }
        return n
    }
}

interface Shape {
    fun area(): Double
}
