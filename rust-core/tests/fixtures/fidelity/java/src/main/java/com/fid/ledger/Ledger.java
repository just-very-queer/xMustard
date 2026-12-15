package com.fid.ledger;

import java.util.ArrayList;
import java.util.List;

public class Ledger {
    private final List<Entry> entries = new ArrayList<>();

    public static Ledger create() {
        return new Ledger();
    }

    public void add(long amount) {
        entries.add(new Entry(amount, 0));
    }

    public long balance() {
        long t = 0;
        for (Entry e : entries) {
            t += e.total();
        }
        return t;
    }
}
