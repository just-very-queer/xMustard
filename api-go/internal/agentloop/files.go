package agentloop

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"xmustard/api-go/internal/redact"
)

const (
	// maxToolResult bounds one tool result in the transcript: the target the Pi and
	// OpenCode adapters use (internal/evidence/shapes.go).
	maxToolResult = 32 << 10
	maxEditFile   = 1 << 20
	maxListed     = 500
	maxScanned    = 5000
	defaultLines  = 800
)

// workspace confines the file tools to one directory. Every path is resolved first, so
// the checks see the real target, and then opened through an os.Root, which the kernel
// lookup itself keeps inside: a link swapped in between cannot lead out.
type workspace struct {
	dir  string // absolute, links resolved
	root *os.Root
}

func openWorkspace(dir string) (*workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &workspace{dir: abs, root: root}, nil
}

func (w *workspace) Close() error { return w.root.Close() }

// resolve returns the path of p below the root with every link followed. With create set
// the last elements may be missing.
func (w *workspace) resolve(p string, create bool) (string, error) {
	if strings.IndexByte(p, 0) >= 0 {
		return "", errors.New("the path holds a NUL byte")
	}
	full := filepath.Clean(p)
	if !filepath.IsAbs(full) {
		full = filepath.Join(w.dir, full)
	}
	missing := ""
	real, err := filepath.EvalSymlinks(full)
	for create && errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(full); lerr == nil {
			return "", fmt.Errorf("%s is a link to nothing", p)
		}
		missing = filepath.Join(filepath.Base(full), missing)
		full = filepath.Dir(full)
		real, err = filepath.EvalSymlinks(full)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s cannot be resolved", p)
	}
	if err != nil {
		// say "outside" before "missing", so the tools do not tell what exists elsewhere
		if rel, rerr := filepath.Rel(w.dir, full); rerr != nil || !filepath.IsLocal(rel) {
			return "", fmt.Errorf("%s is outside the workspace", p)
		}
		return "", fmt.Errorf("%s does not exist", p)
	}
	rel, err := filepath.Rel(w.dir, filepath.Join(real, missing))
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside the workspace", p)
	}
	return rel, nil
}

func (w *workspace) openFile(rel string, flag int) (*os.File, error) {
	f, err := w.root.OpenFile(rel, flag|openNonblock, 0)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be opened", rel)
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	return f, nil
}

func (w *workspace) read(p string, offset, limit int) (string, error) {
	rel, err := w.resolve(p, false)
	if err != nil {
		return "", err
	}
	if redact.IsSecretPath(rel) {
		return "", fmt.Errorf("%s is a credentials file and is not read", rel)
	}
	f, err := w.openFile(rel, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer f.Close()
	offset = max(offset, 1)
	if limit <= 0 {
		limit = defaultLines
	}
	r := bufio.NewReaderSize(f, 32<<10)
	if start, _ := r.Peek(8 << 10); bytes.IndexByte(start, 0) >= 0 {
		return "", fmt.Errorf("%s is a binary file", rel)
	}
	const room = maxToolResult - 256 // for the note
	var out []byte
	for line := 1; ; {
		part, err := r.ReadSlice('\n')
		if line >= offset {
			if len(out)+len(part) > room {
				part = part[:room-len(out)]
				for i := 0; i < utf8.UTFMax && len(part) > 0 && !utf8.Valid(part); i++ {
					part = part[:len(part)-1]
				}
				out = append(out, part...)
				return fmt.Sprintf("%s\n[cut at %d bytes in line %d; read on with offset]", out, room, line), nil
			}
			out = append(out, part...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue // still inside a long line
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return "", fmt.Errorf("%s cannot be read", rel)
			}
			if len(out) == 0 && (offset > 1 || line > 1) {
				return fmt.Sprintf("[%s ends before line %d]", rel, offset), nil
			}
			return string(out), nil
		}
		if line++; line >= offset+limit {
			if _, err := r.Peek(1); err != nil {
				return string(out), nil
			}
			return fmt.Sprintf("%s[more lines follow; read on with offset %d]", out, line), nil
		}
	}
}

func (w *workspace) list(p string) (string, error) {
	rel, err := w.resolve(p, false)
	if err != nil {
		return "", err
	}
	d, err := w.root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("%s cannot be opened", rel)
	}
	defer d.Close()
	entries, err := d.ReadDir(maxScanned)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("%s is not a directory", rel)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var b strings.Builder
	for i, e := range entries {
		if i == maxListed || b.Len() > maxToolResult-512 {
			fmt.Fprintf(&b, "[%d more entries left out]\n", len(entries)-i)
			break
		}
		b.WriteString(e.Name())
		switch {
		case e.IsDir():
			b.WriteByte('/')
		case e.Type()&fs.ModeSymlink != 0:
			b.WriteByte('@')
		}
		b.WriteByte('\n')
	}
	if len(entries) == maxScanned {
		b.WriteString("[the directory was not read to its end]\n")
	}
	if b.Len() == 0 {
		return "[empty directory]", nil
	}
	return b.String(), nil
}

// edit replaces the one occurrence of old by new in a file, or creates the file when old
// is empty. allow, when set, limits which resolved paths may change. It returns the
// changed path.
func (w *workspace) edit(p, old, new string, allow func(rel string) error) (string, error) {
	rel, err := w.resolve(p, old == "")
	if err != nil {
		return "", err
	}
	if rel == "." {
		return "", errors.New("path is required")
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(part, ".git") {
			// a hook or an alias written there would run outside the command check
			return "", errors.New("files under .git are not edited")
		}
	}
	if redact.IsSecretPath(rel) {
		return "", fmt.Errorf("%s is a credentials file and is not edited", rel)
	}
	if allow != nil {
		if err := allow(rel); err != nil {
			return "", err
		}
	}
	if len(new) > maxEditFile {
		return "", fmt.Errorf("new_string exceeds %d bytes", maxEditFile)
	}
	if old == "" {
		if dir := filepath.Dir(rel); dir != "." {
			if err := w.root.MkdirAll(dir, 0o755); err != nil {
				return "", fmt.Errorf("the directory of %s cannot be created", rel)
			}
		}
		f, err := w.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s exists; give the old_string to replace", rel)
		}
		if err != nil {
			return "", fmt.Errorf("%s cannot be created", rel)
		}
		_, err = f.WriteString(new)
		return rel, errors.Join(err, f.Close())
	}
	f, err := w.openFile(rel, os.O_RDWR)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEditFile+1))
	if err != nil {
		return "", fmt.Errorf("%s cannot be read", rel)
	}
	if len(data) > maxEditFile {
		return "", fmt.Errorf("%s exceeds %d bytes", rel, maxEditFile)
	}
	if old == new {
		return "", errors.New("old_string and new_string are the same")
	}
	switch n := bytes.Count(data, []byte(old)); n {
	case 0:
		return "", fmt.Errorf("old_string is not in %s; read the file and copy it exactly", rel)
	case 1:
	default:
		return "", fmt.Errorf("old_string occurs %d times in %s; add surrounding lines to make it unique", n, rel)
	}
	next := bytes.Replace(data, []byte(old), []byte(new), 1)
	if len(next) > maxEditFile {
		return "", fmt.Errorf("%s would exceed %d bytes", rel, maxEditFile)
	}
	// in place, so the file keeps its mode, owner and links
	if _, err := f.WriteAt(next, 0); err != nil {
		return "", fmt.Errorf("%s cannot be written: the edit may be partial", rel)
	}
	if err := f.Truncate(int64(len(next))); err != nil {
		return "", fmt.Errorf("%s cannot be written: the edit may be partial", rel)
	}
	return rel, f.Close()
}

// clip bounds s to limit bytes, note included, on a character boundary.
func clip(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	note := fmt.Sprintf("\n[cut: %d of %d bytes shown; narrow the request for the rest]", max(limit-96, 0), len(s))
	return strings.ToValidUTF8(s[:max(limit-96, 0)], "") + note, true
}
