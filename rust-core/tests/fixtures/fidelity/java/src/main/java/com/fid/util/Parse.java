package com.fid.util;

public class Parse {
    public static long amount(String s) {
        try {
            return MathUtil.clamp(Long.parseLong(s));
        } catch (NumberFormatException e) {
            return 0;
        }
    }
}
