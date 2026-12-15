// cx cyclo=1 cog=0 nest=0
int plain(int a) {
    return a + 1;
}

// cx cyclo=4 cog=6 nest=3
int nested(int *xs, int len) {
    int n = 0;
    for (int k = 0; k < len; k++) {
        if (xs[k] > 0) {
            while (n < xs[k]) {
                n++;
            }
        }
    }
    return n;
}

// cx cyclo=4 cog=4 nest=1
const char *grade(int n) {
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
int logic(int a, int b, int c, int d) {
    if (a && b || c && d) {
        return 1;
    }
    return 0;
}

// cx cyclo=3 cog=1 nest=1
int kind(int n) {
    switch (n) {
    case 1:
        return 10;
    case 2:
        return 20;
    default:
        return 0;
    }
}

// cx cyclo=2 cog=2 nest=1
int fact(int n) {
    if (n <= 1) {
        return 1;
    }
    return n * fact(n - 1);
}

// cx cyclo=3 cog=3 nest=1
int clamp(int a) {
    if (a < 0) {
        goto out;
    }
    return a > 9 ? 9 : a;
out:
    return 0;
}

int declared(int a);
