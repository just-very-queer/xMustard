package gitdiff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The Go copy renders exactly the golden lines it implements (every line except the
// symbols mode, which only the Rust core runs), in the golden's order.
func TestPolicyMatchesTheGoldenSpec(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "rust-core", "src", "testdata", "gitdiff_policy.golden"))
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "symbols") {
			continue
		}
		want.WriteString(line + "\n")
	}
	if got := RenderPolicy(); got != want.String() {
		t.Fatalf("policy differs from the golden spec:\n got:\n%s\nwant:\n%s", got, want.String())
	}
}

func TestRefsShapedLikeOptionsAreRefused(t *testing.T) {
	for _, bad := range []string{"", "-x", "--output=/tmp/x", "a b", "a\nb", "a\x00b", strings.Repeat("x", MaxRefLen+1)} {
		if err := CheckRef(bad); !errors.Is(err, ErrBadRef) {
			t.Fatalf("%q: want ErrBadRef, got %v", bad, err)
		}
	}
	for _, good := range []string{"HEAD", "main", "origin/main", "HEAD~2", "v1^{commit}"} {
		if err := CheckRef(good); err != nil {
			t.Fatalf("%q: %v", good, err)
		}
	}
}

// A Git child never sees the caller's GIT_* or XMUSTARD_* variables, and it ignores the
// global configuration.
func TestEnvScrubsAndIsolates(t *testing.T) {
	t.Setenv("GIT_DIR", "/elsewhere")
	t.Setenv("XMUSTARD_APPROVER_TOKEN", "secret")
	env := Env()
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "XMUSTARD_") {
			t.Fatalf("leaked %q", kv)
		}
	}
	for _, kv := range IsolationEnv {
		if !slices.Contains(env, kv) {
			t.Fatalf("missing %q", kv)
		}
	}
}

func TestResolveCommitReadsOnlyCommits(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(Env(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
			"GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")
	ctx := context.Background()
	id, err := ResolveCommit(ctx, dir, "HEAD", time.Minute)
	if err != nil || len(id) < 40 {
		t.Fatalf("HEAD: %q %v", id, err)
	}
	for _, bad := range []string{"HEAD^{tree}", "no-such-ref", "-h"} {
		if _, err := ResolveCommit(ctx, dir, bad, time.Minute); !errors.Is(err, ErrBadRef) {
			t.Fatalf("%q: want ErrBadRef, got %v", bad, err)
		}
	}
}

// The review diff is a tree-to-tree diff, so a merge head among the commits is never
// rendered as a merge: the listing is the whole change from the base, including the
// second parent's content, and the bytes are the same whatever the repository's
// diff.diffMerges says.
func TestMergeHeadIsDiffedAsTheWholeChangeFromTheBase(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(Env(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
			"GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	write("a.txt", "a\n")
	git("add", ".")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	git("checkout", "-q", "-b", "feature")
	write("feature.txt", "feature\n")
	write("a.txt", "a\nfeature\n")
	git("add", ".")
	git("commit", "-q", "-m", "feature")
	git("checkout", "-q", "main")
	write("main.txt", "main\n")
	write("a.txt", "a\nmain\n")
	git("add", ".")
	git("commit", "-q", "-m", "main")
	git("checkout", "-q", "feature")
	cmd := exec.Command("git", "merge", "-q", "--no-edit", "main")
	cmd.Dir = dir
	cmd.Env = append(Env(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com")
	_ = cmd.Run() // a conflict is fine; the merge commit is taken from the tree below
	write("a.txt", "a\nmerged\n")
	git("add", ".")
	git("commit", "-q", "-m", "merge")
	head := git("rev-parse", "HEAD")
	if parents := strings.Fields(git("rev-list", "--parents", "-n", "1", head)); len(parents) != 3 {
		t.Fatalf("%s is not a merge commit: %v", head, parents)
	}
	ctx := context.Background()
	changed := func(args []string) []string {
		var buf bytes.Buffer
		if err := Run(ctx, dir, &buf, time.Minute, args...); err != nil {
			t.Fatalf("git %v: %v", args[:3], err)
		}
		return strings.Split(strings.TrimSuffix(buf.String(), "\x00"), "\x00")
	}
	got := changed(ChangedFilesArgs(base, head))
	want := []string{"a.txt", "feature.txt", "main.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("changed files %v, want %v", got, want)
	}
	// What the review shows is the whole change from the merge base, so it includes the
	// second parent's feature.txt; a diff against the merge's first parent would be the
	// narrower change the merge itself resolved, which is a different question and is not
	// what the review's two-point diff answers.
	if got, want := changed(ChangedFilesArgs(git("rev-parse", "HEAD^1"), head)), []string{"a.txt", "main.txt"}; !slices.Equal(got, want) {
		t.Fatalf("first-parent changed files %v, want %v", got, want)
	}
	if got, want := changed([]string{"diff", "--name-only", "-z", "--no-renames", base, head, "--"}), []string{"a.txt", "feature.txt", "main.txt"}; !slices.Equal(got, want) {
		t.Fatalf("unflagged files %v, want %v", got, want)
	}
	// The pinned options make diff.diffMerges inert: a tree-to-tree diff never renders a
	// merge, with or without the configuration, so the two digest the same bytes.
	git("config", "diff.diffMerges", "combined")
	digest := func(args []string) string {
		var buf bytes.Buffer
		if err := Run(ctx, dir, &buf, time.Minute, args...); err != nil {
			t.Fatalf("git %v: %v", args[:3], err)
		}
		sum := sha256.Sum256(buf.Bytes())
		return hex.EncodeToString(sum[:])
	}
	withConfig := digest(ReviewDiffArgs(base, head))
	git("config", "--unset", "diff.diffMerges")
	plain := digest(ReviewDiffArgs(base, head))
	if withConfig != plain {
		t.Fatalf("the reviewed bytes changed with diff.diffMerges: %s vs %s", withConfig, plain)
	}
}

// A run the context ended reports the context's class, never the exit status of the Git
// it killed: a Git told to run past a deadline exits non-zero, and Cmd.Run prefers that
// exit error. A caller that classified by it alone would retry a timed-out read, so
// both Run and ResolveCommit keep the context's error.
func TestTimedOutRunsKeepTheContextsClass(t *testing.T) {
	dir := t.TempDir()
	// A deadline that has already passed: the Git is never started, and the run answers
	// the context, not "not started" or an exit status.
	ctx, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	for name, run := range map[string]func(time.Duration) error{
		"Run": func(d time.Duration) error { return Run(ctx, dir, io.Discard, d, "rev-parse", "HEAD") },
		"ResolveCommit": func(d time.Duration) (err error) {
			_, err = ResolveCommit(ctx, dir, "HEAD", d)
			return err
		},
	} {
		if err := run(time.Minute); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrBadRef) {
			t.Fatalf("%s after the deadline: %v", name, err)
		}
	}
	// A cancel in flight (not a wait for Git to notice it) is the same class.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if err := Run(cctx, dir, io.Discard, time.Minute, "rev-parse", "HEAD"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled run: %v", err)
	}
	if _, err := ResolveCommit(cctx, dir, "HEAD", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled resolve: %v", err)
	}
}
