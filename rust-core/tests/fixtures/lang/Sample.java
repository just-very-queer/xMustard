package com.example;

import java.util.List;
import static java.lang.Math.*;

/** Doc comment with STRING_ONLY_WORD. */
public class Sample extends Base implements Runnable, Comparable<Sample> {
    // COMMENT_ONLY_WORD
    private int count;

    public Sample(int count) {
        this.count = count;
    }

    public int compute(int a, String b) {
        String s = "STRING_ONLY_WORD";
        return helper(a) + count;
    }

    private void hidden() {}

    interface Listener {
        void onEvent(int code);
    }

    enum Mode { FAST, SLOW }

    void binds(List<Sample> items, Object o) throws Exception {
        for (Sample it : items) { it.hidden(); }
        items.forEach(x -> x.hidden());
        items.forEach((p, q) -> p.hidden());
        try (Sample r = new Sample(1)) { r.hidden(); } catch (RuntimeException e) { e.getMessage(); }
        if (o instanceof Sample s2) { s2.hidden(); }
        switch (o) { case Sample t -> t.hidden(); default -> {} }
    }
}
