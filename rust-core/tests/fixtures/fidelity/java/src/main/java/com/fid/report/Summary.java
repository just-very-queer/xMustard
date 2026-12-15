package com.fid.report;

import com.fid.ledger.Audit;
import com.fid.ledger.Ledger;

public class Summary {
    public static String of(Ledger l) {
        return Report.header() + (Audit.check(l) ? "ok" : "failed");
    }
}
