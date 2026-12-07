package main

import (
	"strings"
	"testing"

	"xmustard/api-go/internal/compaction"
	"xmustard/api-go/internal/evidence"
	"xmustard/api-go/internal/hooks"
)

// Every adapter this daemon serves declares a compaction policy (WS-N15), so startup
// passes with the shipped table and the served list is exactly the declared one: a new
// capture client or hook client with no declaration would fail here before it fails at
// startup.
func TestCompactionAdaptersAreDeclared(t *testing.T) {
	t.Setenv("XMUSTARD_DATA_DIR", t.TempDir())
	if err := validateStartup(loadServerConfig(t.TempDir())); err != nil {
		t.Fatalf("startup refused the shipped compaction table: %v", err)
	}
	for _, name := range servedCompactionAdapters() {
		if _, ok := compaction.LookupPolicy(name); !ok {
			t.Errorf("served adapter %q declares no compaction policy", name)
		}
	}
	// the served list covers every evidence client and every hook client's name and format
	for _, name := range evidence.ClientNames() {
		if err := compaction.RequireAdapters([]string{name}); err != nil {
			t.Errorf("evidence client %q: %v", name, err)
		}
	}
	for _, c := range hooks.Clients {
		if err := compaction.RequireAdapters([]string{c.Name, c.Format}); err != nil {
			t.Errorf("hook client %q: %v", c.Name, err)
		}
	}
}

// An adapter with no declaration is a startup error: validateStartup returns the
// compaction check's error rather than serving a build that carries a conversation it
// cannot say anything about.
func TestCompactionMissingAdapterFailsStartup(t *testing.T) {
	t.Setenv("XMUSTARD_DATA_DIR", t.TempDir())
	cfg := loadServerConfig(t.TempDir())
	cfg.compactionErr = compaction.RequireAdapters(append(servedCompactionAdapters(), "netscape-n15"))
	err := validateStartup(cfg)
	if err == nil || !strings.Contains(err.Error(), "netscape-n15") {
		t.Fatalf("startup accepted an undeclared adapter: %v", err)
	}
}
