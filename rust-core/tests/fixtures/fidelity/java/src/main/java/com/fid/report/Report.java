package com.fid.report;

import com.fid.ledger.Ledger;
import com.fid.util.Format;

public class Report {
    public static String header() {
        return "balance: ";
    }

    public static String render(Ledger l) {
        return header() + Format.amount(l.balance());
    }
}
