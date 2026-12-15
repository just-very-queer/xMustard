package com.fid.util;

public class Format {
    public static String amount(long n) {
        return (n / 100) + "." + pad(n % 100);
    }

    static String pad(long n) {
        return n < 10 ? "0" + n : Long.toString(n);
    }
}
