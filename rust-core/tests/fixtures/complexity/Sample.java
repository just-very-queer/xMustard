public class Sample {
    // cx cyclo=1 cog=0 nest=0
    public int plain(int a) {
        return a + 1;
    }

    // cx cyclo=4 cog=6 nest=3
    public int nested(int[] xs) {
        int n = 0;
        for (int x : xs) {
            if (x > 0) {
                for (int i = 0; i < x; i++) {
                    n += i;
                }
            }
        }
        return n;
    }

    // cx cyclo=4 cog=4 nest=1
    public String grade(int n) {
        if (n > 90) {
            return "a";
        } else if (n > 80) {
            return "b";
        } else if (n > 70) {
            return "c";
        } else {
            return "d";
        }
    }

    // cx cyclo=5 cog=4 nest=1
    public boolean logic(boolean a, boolean b, boolean c, boolean d) {
        if (a && b || c && d) {
            return true;
        }
        return false;
    }

    // cx cyclo=3 cog=1 nest=1
    public String kind(int n) {
        switch (n) {
            case 1:
                return "one";
            case 2:
                return "two";
            default:
                return "many";
        }
    }

    // cx cyclo=2 cog=2 nest=1
    public int fact(int n) {
        if (n <= 1) {
            return 1;
        }
        return n * fact(n - 1);
    }

    // cx cyclo=3 cog=3 nest=2
    public int safe(java.util.function.IntSupplier f) {
        try {
            return f.getAsInt();
        } catch (RuntimeException e) {
            return e.getMessage() == null ? 1 : 0;
        }
    }

    // cx cyclo=4 cog=7 nest=3
    public boolean find(int[][] grid) {
        outer:
        for (int[] row : grid) {
            for (int v : row) {
                if (v < 0) {
                    break outer;
                }
            }
        }
        return false;
    }

    // a static method recurses through its class name
    // cx cyclo=2 cog=2 nest=1
    public static int fall(int n) {
        if (n <= 1) {
            return 1;
        }
        return n * Sample.fall(n - 1);
    }

    // a ternary in a loop's init is header, not nested inside the loop
    // cx cyclo=3 cog=2 nest=1
    public int start(int n, boolean f) {
        int t = 0;
        for (int i = f ? 0 : 1; i < n; i++) {
            t++;
        }
        return t;
    }

    // cx cyclo=2 cog=2 nest=2
    public long each(java.util.List<Integer> xs) {
        return xs.stream().filter(x -> x > 0 ? true : false).count();
    }
}

interface Shape {
    double area();
}
