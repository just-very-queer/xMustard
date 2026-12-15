package com.acme.app;

import com.acme.gone.Thing;
import javax.annotation.processing.Processor;
import org.other.Lib;

public class Main {
    void run() {
        Thing.make();
        Processor.check();
        Lib.call();
    }
}
