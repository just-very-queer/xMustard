package com.fid.api;

import com.fid.report.Report;
import com.fid.store.Store;

public class Api {
    public static String serve() {
        return Report.render(new Store().lookup("default"));
    }
}
