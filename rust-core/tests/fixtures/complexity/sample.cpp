#include <vector>

// cx cyclo=4 cog=6 nest=3
int nested(const std::vector<int>& xs) {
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
int grade(int n) {
    if (n > 90) {
        return 4;
    } else if (n > 80) {
        return 3;
    } else if (n > 70) {
        return 2;
    } else {
        return 1;
    }
}

// cx cyclo=3 cog=3 nest=2
int safe(int (*f)()) {
    try {
        return f();
    } catch (const std::exception& e) {
        return e.what() ? 1 : 0;
    }
}

// cx cyclo=3 cog=5 nest=3
int each(const std::vector<int>& xs) {
    int n = 0;
    std::for_each(xs.begin(), xs.end(), [&](int x) {
        for (int i = 0; i < x; i++) {
            if (i % 2 == 0) {
                n++;
            }
        }
    });
    return n;
}

class Tree {
public:
    // cx cyclo=2 cog=2 nest=1
    int depth(int n) {
        if (n == 0) {
            return 0;
        }
        return this->depth(n - 1);
    }
    int size();
};

// an out-of-line member definition recurses through the scope it is defined in
// cx cyclo=2 cog=2 nest=1
int Tree::size() {
    if (depth(0) > 0) {
        return 0;
    }
    return Tree::size();
}
