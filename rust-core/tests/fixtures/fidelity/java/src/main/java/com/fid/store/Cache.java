package com.fid.store;

import com.fid.ledger.Audit;

public class Cache {
    public static boolean warm(Store s) {
        return Audit.check(s.lookup("default"));
    }
}
