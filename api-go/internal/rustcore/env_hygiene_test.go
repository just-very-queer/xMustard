package rustcore

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Rust children inherit the environment unchanged except on Linux, where glibc arenas
// are capped.
func TestCoreCommandEnvHygiene(t *testing.T) {
	cmd := coreCommandContext(context.Background(), "search", "x")
	if runtime.GOOS != "linux" && cmd.Env != nil {
		t.Fatalf("non-Linux core command must inherit the environment, got %d vars", len(cmd.Env))
	}
	if runtime.GOOS == "linux" && os.Getenv("MALLOC_ARENA_MAX") == "" {
		found := false
		for _, kv := range cmd.Env {
			found = found || kv == "MALLOC_ARENA_MAX=2"
		}
		if !found {
			t.Fatal("Linux core command must cap glibc arenas")
		}
	}
}

// The arena cap is for the Rust core alone. Subcommands that run external programs (a
// managed or verification command, a live language server) inherit the operator's
// environment unchanged: the core builds its child's environment itself
// (rust-core/src/childenv.rs, WS-21B), so a Go-side cap on the core process would shape
// the core's own malloc and not what the child sees. With the cap stood in, a managed
// command's core never sees the variable, while a search core does.
func TestArenaCapNeverReachesExternalPrograms(t *testing.T) {
	withPool(t, 64<<20)
	t.Setenv("MALLOC_ARENA_MAX", "")
	os.Unsetenv("MALLOC_ARENA_MAX")
	prev := childEnv
	childEnv = func() []string { return append(os.Environ(), "MALLOC_ARENA_MAX=2") }
	t.Cleanup(func() { childEnv = prev })
	core := filepath.Join(t.TempDir(), "xmustard-core")
	if err := os.WriteFile(core, []byte("#!/bin/sh\nprintf '%s' \"${MALLOC_ARENA_MAX-unset}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XMUSTARD_CORE_BIN", core)

	out, err := runCoreCtx(context.Background(), "search", "x")
	if err != nil || string(out) != "2" {
		t.Fatalf("a search core gets the cap: %q %v", out, err)
	}
	for _, sub := range []string{"run-managed-command", "run-verification-profile", "run-verification-command"} {
		stdout, _, _, err := runBoundedCmd(coreCommandContext(context.Background(), sub, "x"))
		if err != nil || string(stdout) != "unset" {
			t.Fatalf("%s must inherit the environment unchanged: %q %v", sub, stdout, err)
		}
	}
	out, err = runCoreCtx(context.Background(), "lsp-hover", "x")
	if err != nil || string(out) != "unset" {
		t.Fatalf("a live LSP session must inherit the environment unchanged: %q %v", out, err)
	}
	for _, sub := range []string{"normalize-lsp-references", "symbolgraph", "goal"} {
		if env := coreCommandContext(context.Background(), sub).Env; !strings.Contains(strings.Join(env, "\n"), "MALLOC_ARENA_MAX=2") {
			t.Fatalf("%s runs no external program and keeps the cap", sub)
		}
	}
}

// The resident worker's fixed mmap threshold is added on Linux only, never overrides an
// operator's own threshold, and keeps an operator's MALLOC_ARENA_MAX: when the operator
// chose the arena count coreChildEnv's environment is nil (inherit), and the threshold is
// then added to the inherited environment as it stands.
func TestServeMmapThresholdEnv(t *testing.T) {
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if e == kv {
				return true
			}
		}
		return false
	}
	const want = "MALLOC_MMAP_THRESHOLD_=" + serveMmapThreshold
	base := func() []string { return []string{"PATH=/bin"} }

	if got := withServeMmapThreshold(nil, "darwin", base); got != nil {
		t.Fatalf("non-Linux must inherit unchanged: %q", got)
	}
	capped := []string{"PATH=/bin", "MALLOC_ARENA_MAX=1"}
	got := withServeMmapThreshold(capped, "linux", base)
	if !has(got, want) || !has(got, "MALLOC_ARENA_MAX=1") {
		t.Fatalf("Linux serve must get the threshold beside its arena cap: %q", got)
	}
	if len(capped) != 2 {
		t.Fatalf("the caller's slice must not be modified: %q", capped)
	}
	operatorArena := func() []string { return []string{"PATH=/bin", "MALLOC_ARENA_MAX=4"} }
	got = withServeMmapThreshold(nil, "linux", operatorArena)
	if !has(got, want) || !has(got, "MALLOC_ARENA_MAX=4") {
		t.Fatalf("an operator's arena count must be kept and the threshold added: %q", got)
	}
	operatorThreshold := []string{"PATH=/bin", "MALLOC_ARENA_MAX=1", "MALLOC_MMAP_THRESHOLD_=65536"}
	got = withServeMmapThreshold(operatorThreshold, "linux", base)
	if has(got, want) || !has(got, "MALLOC_MMAP_THRESHOLD_=65536") || len(got) != 3 {
		t.Fatalf("an operator's threshold must win: %q", got)
	}
	if got := withServeMmapThreshold(nil, "linux", func() []string { return []string{"MALLOC_MMAP_THRESHOLD_=1"} }); got != nil {
		t.Fatalf("an inherited operator threshold means inherit unchanged: %q", got)
	}

	// coreChildEnv gives the threshold to serve alone.
	if runtime.GOOS == "linux" && os.Getenv("MALLOC_MMAP_THRESHOLD_") == "" {
		if !has(coreChildEnv("serve"), want) {
			t.Fatal("the resident worker must get the fixed mmap threshold")
		}
		if has(coreChildEnv("search"), want) {
			t.Fatal("a one-shot core must not get the serve threshold")
		}
	}
}
