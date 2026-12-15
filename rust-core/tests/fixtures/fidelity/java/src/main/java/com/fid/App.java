package com.fid;

import com.fid.ledger.Ledger;
import com.fid.report.Report;
import com.fid.util.Parse;

public class App {
    public static void main(String[] args) {
        Ledger l = Ledger.create();
        l.add(Parse.amount("12"));
        System.out.println(Report.render(l));
    }
}
