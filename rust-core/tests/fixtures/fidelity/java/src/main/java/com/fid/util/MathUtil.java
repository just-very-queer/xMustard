package com.fid.util;

public class MathUtil {
    public static long clamp(long n) {
        return n < 0 ? 0 : n;
    }

    public static long sumAll(long... xs) {
        long t = 0;
        for (long x : xs) {
            t += x;
        }
        return clamp(t);
    }
}
