package agentloop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testWorkspace(t *testing.T) (*workspace, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(base, "ws")
	must(os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	must(os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	must(os.MkdirAll(filepath.Join(base, "ws-other"), 0o755))
	must(os.WriteFile(filepath.Join(base, "ws-other", "secret.txt"), []byte("outside"), 0o644))
	must(os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("one two two"), 0o600))
	must(os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]"), 0o644))
	must(os.WriteFile(filepath.Join(root, "bin"), []byte("a\x00b"), 0o644))
	must(os.Symlink(filepath.Join(base, "ws-other"), filepath.Join(root, "out")))
	must(os.Symlink("../../ws-other/secret.txt", filepath.Join(root, "sub", "out.txt")))
	must(os.Symlink("sub", filepath.Join(root, "in")))
	must(os.Symlink(".git", filepath.Join(root, "g")))
	must(os.Symlink("nowhere", filepath.Join(root, "dangling")))
	w, err := openWorkspace(root)
	must(err)
	t.Cleanup(func() { w.Close() })
	return w, base
}

func TestFileToolsStayInTheWorkspace(t *testing.T) {
	w, base := testWorkspace(t)
	for _, p := range []string{"../ws-other/secret.txt", "out/secret.txt", "sub/out.txt", filepath.Join(base, "ws-other", "secret.txt"),
		"/etc/passwd", "sub/../../ws-other/secret.txt", "../missing", "in/../../ws-other/secret.txt", "a\x00b"} {
		if s, err := w.read(p, 0, 0); err == nil {
			t.Errorf("read %q gave %q", p, s)
		}
		if _, err := w.edit(p, "outside", "changed", nil); err == nil {
			t.Errorf("edit %q worked", p)
		}
	}
	for _, p := range []string{"out", "..", "/", base} {
		if s, err := w.list(p); err == nil {
			t.Errorf("list %q gave %q", p, s)
		}
	}
	for _, p := range []string{"out/new.txt", "../new.txt", "dangling", "../ws-other/x/y", ".git/hooks/post-commit", ".GIT/x", "g/hooks/x", ".env", "."} {
		if _, err := w.edit(p, "", "x", nil); err == nil {
			t.Errorf("created %q", p)
		}
	}
	if _, err := w.edit("g/config", "[core]", "[alias]", nil); err == nil {
		t.Error("edited .git through a link")
	}
	if b, _ := os.ReadFile(filepath.Join(base, "ws-other", "secret.txt")); string(b) != "outside" {
		t.Fatalf("the outside file is now %q", b)
	}
}

func TestFileTools(t *testing.T) {
	w, _ := testWorkspace(t)
	for _, p := range []string{"sub/a.txt", "in/a.txt", filepath.Join(w.dir, "sub", "a.txt"), "./sub/../sub/a.txt"} {
		if s, err := w.read(p, 0, 0); err != nil || s != "one two two" {
			t.Errorf("read %q: %q %v", p, s, err)
		}
	}
	for _, p := range []string{"bin", "sub", "missing"} {
		if s, err := w.read(p, 0, 0); err == nil {
			t.Errorf("read %q gave %q", p, s)
		}
	}
	if s, err := w.list(""); err != nil || s != ".git/\nbin\ndangling@\ng@\nin@\nout@\nsub/\n" {
		t.Errorf("list %q %v", s, err)
	}
	for _, old := range []string{"two", "absent", "one"} { // ambiguous, missing, same as new
		if _, err := w.edit("sub/a.txt", old, "one", nil); err == nil {
			t.Errorf("edit of %q worked", old)
		}
	}
	if _, err := w.edit("sub/a.txt", "", "x", nil); err == nil {
		t.Error("an existing file was created again")
	}
	if rel, err := w.edit("in/a.txt", "one two", "1", nil); err != nil || rel != "sub/a.txt" {
		t.Errorf("%q %v", rel, err)
	}
	st, _ := os.Stat(filepath.Join(w.dir, "sub/a.txt"))
	if b, _ := os.ReadFile(filepath.Join(w.dir, "sub/a.txt")); string(b) != "1 two" || st.Mode().Perm() != 0o600 {
		t.Errorf("%q %v", b, st.Mode())
	}
	if rel, err := w.edit("new/deep/f.txt", "", "hi", nil); err != nil || rel != "new/deep/f.txt" {
		t.Errorf("%q %v", rel, err)
	}
}

func TestBashTimeoutStopsTheGroup(t *testing.T) {
	dir := t.TempDir()
	began := time.Now()
	out, ok := runBash(context.Background(), dir, "echo start; (sleep 3; touch late) & sleep 60", 300*time.Millisecond)
	if ok || !strings.Contains(out, "start") || !strings.Contains(out, "timed out") || time.Since(began) > 3*time.Second {
		t.Fatalf("%q %v after %s", out, ok, time.Since(began))
	}
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(filepath.Join(dir, "late")); err == nil {
		t.Fatal("a background process outlived the command")
	}
}

func TestBashEnvironment(t *testing.T) {
	t.Setenv("XMUSTARD_MODEL_API_KEY", "k-1")
	t.Setenv("XMUSTARD_API_TOKEN", "k-2")
	t.Setenv("SOME_SECRET_THING", "k-3")
	t.Setenv("PLAIN", "kept")
	out, _ := runBash(context.Background(), t.TempDir(), "env", 0)
	if strings.Contains(out, "k-1") || strings.Contains(out, "k-2") || strings.Contains(out, "k-3") || !strings.Contains(out, "PLAIN=kept") {
		t.Fatalf("environment:\n%s", out)
	}
}

// The command check cannot see into a script; the push must fail there as well.
func TestPushFromAScriptFails(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	setup := `git init -q --bare remote.git && git init -q work && cd work && git remote add origin ../remote.git &&
git -c user.name=a -c user.email=a@example.invalid commit -q --allow-empty -m x && git branch -M main
printf 'git push origin main; git push "$PWD/../remote.git" main\n' > p.sh`
	if out, err := exec.Command("bash", "-c", "cd "+dir+" && "+setup).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out, ok := runBash(context.Background(), filepath.Join(dir, "work"), "bash p.sh", 0)
	if ok || !strings.Contains(out, "xmustard-refuses-push") {
		t.Fatalf("%q", out)
	}
	if refs, _ := exec.Command("git", "-C", filepath.Join(dir, "remote.git"), "for-each-ref").Output(); len(refs) != 0 {
		t.Fatalf("the push landed: %s", refs)
	}
}

func TestHeadTail(t *testing.T) {
	for _, chunk := range []int{1, 3, 7, 100} {
		h := &headTail{limit: 9}
		s := "abcdefghijklmnopqrstuvwxyz"
		for i := 0; i < len(s); i += chunk {
			_, _ = h.Write([]byte(s[i:min(i+chunk, len(s))]))
		}
		if got := h.String(); got != "abc\n[... 17 bytes left out ...]\nuvwxyz" {
			t.Errorf("chunk %d: %q", chunk, got)
		}
	}
	h := &headTail{limit: 9}
	_, _ = h.Write([]byte("abcdefg"))
	if h.String() != "abcdefg" {
		t.Errorf("%q", h.String())
	}
}
