package com.fid.store;

import com.fid.ledger.Ledger;
import java.util.HashMap;
import java.util.Map;

public class Store {
    private final Map<String, Ledger> books = new HashMap<>();

    public void save(String name, Ledger l) {
        books.put(name, l);
    }

    public Ledger lookup(String name) {
        return books.computeIfAbsent(name, k -> Ledger.create());
    }
}
