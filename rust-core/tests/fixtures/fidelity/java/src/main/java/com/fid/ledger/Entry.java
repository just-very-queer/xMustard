package com.fid.ledger;

public class Entry {
    private final long amount;
    private final long fee;

    public Entry(long amount, long fee) {
        this.amount = amount;
        this.fee = fee;
    }

    public long total() {
        return amount + fee;
    }
}
