package com.fid.ledger;

public class Audit {
    public static boolean check(Ledger l) {
        return l.balance() >= 0;
    }
}
