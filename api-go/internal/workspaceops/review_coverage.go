//go:build review

package workspaceops

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"xmustard/api-go/internal/gitdiff"
	"xmustard/api-go/internal/govstore"
	"xmustard/api-go/internal/redact"
)

// Deterministic review coverage (WS-N10, OQ-N10 default). Before a record accepts the
// reviewer's coverage report, the review classifies every changed file itself, so the
// denominator and each file's state are evidence, not the reviewer's claim:
//
//   - a secret path and a submodule (a gitlink, whose content is a commit, not a file) are
//     excluded;
//   - a file whose content at the reviewed head cannot be read is unreadable: Git answers
//     `cat-file --batch-check` "missing" for an absent object and for a corrupt one,
//     because it cannot unpack the latter either;
//   - a file that is not a file (a tree or commit where a blob should be) is unreadable;
//   - a file larger than MaxReviewFileBytes is oversized.
//
// An ordinary deleted file is reviewable from its old side, which the diff shows, so it
// stays changed; a secret path or a gitlink is excluded even when it was deleted (the
// diff that removes a .env shows the secret). A file the review classified as unreadable,
// oversized or excluded is not_reviewed with that reason whatever the reviewer reports, so
// it can never yield a clean verdict; the reviewer's own note for it is kept as the
// record's declared text.

// MaxReviewFileBytes bounds the size of one changed file a review accepts at head. A larger
// file is listed not_reviewed(oversized), never read: the review learns a blob's size from
// Git without reading it, so this bound costs no read. A variable so a test can lower it.
var MaxReviewFileBytes = int64(8 << 20)

// ChangedFile is one changed path with the classification the review computed for it.
type ChangedFile struct {
	// Path is the changed path (a rename counts both paths, as the review diff does).
	Path string
	// Kind is the review's classification: govstore.KindChanged, or one of the closed file
	// reasons unreadable, oversized, excluded.
	Kind string
	// Detail is the specific cause behind the kind ("missing object", "not a file",
	// "submodule", "secret path", "N bytes over M"). It is not stored per file; the record
	// lists the closed reason.
	Detail string
}

// NotReviewed reports whether the review classified the file as not reviewable.
func (c ChangedFile) NotReviewed() bool { return c.Kind != govstore.KindChanged }

// changedFileEntry is one file of gitdiff.ChangedEntriesArgs's raw output.
type changedFileEntry struct {
	oldMode, newMode string
	oldOID, newOID   string
	status           string
	path             string
}

// classifyChangedFiles classifies every file the change touches, in the diff's order. It is
// the coverage denominator: one entry per changed path, each classified before the
// reviewer's report is read. Every changed path appears exactly once.
func classifyChangedFiles(ctx context.Context, root, from, to string) ([]ChangedFile, error) {
	entries, err := changedEntries(ctx, root, from, to)
	if err != nil {
		return nil, err
	}
	if len(entries) > govstore.MaxReviewChangedFiles {
		return nil, fmt.Errorf("%d changed files, at most %d per record: %w", len(entries), govstore.MaxReviewChangedFiles, ErrInvalidInput)
	}
	objs := newObjectReader(ctx, root)
	defer objs.close()
	out := make([]ChangedFile, 0, len(entries))
	for _, e := range entries {
		out = append(out, objs.classify(e))
	}
	if objs.err != nil {
		return nil, objs.err
	}
	return out, nil
}

// changedEntries reads the raw changed-file entries between two commits, NUL separated,
// from the same tree-to-tree diff the review digests (a merge head is the whole change
// from the merge base).
func changedEntries(ctx context.Context, root, from, to string) ([]changedFileEntry, error) {
	var out bytes.Buffer
	if err := reviewGit(ctx, root, &out, gitdiff.ChangedEntriesArgs(from, to)...); err != nil {
		return nil, fmt.Errorf("changed files %s..%s: %w", from, to, err)
	}
	return parseChangedEntries(out.Bytes())
}

// parseChangedEntries reads raw diff output: after each ":<oldmode> <newmode> <oldoid>
// <newoid> <status>" record, one NUL-terminated path (unrenamed, so never two). A record
// this cannot read fails the parse rather than silently dropping a file from the
// denominator.
func parseChangedEntries(data []byte) ([]changedFileEntry, error) {
	var out []changedFileEntry
	rest := data
	for len(rest) > 0 {
		hdr, ok := bytes.CutPrefix(rest, []byte(":"))
		if !ok {
			return nil, fmt.Errorf("%w: a raw diff record does not start with ':'", ErrInvalidInput)
		}
		line, after, ok := bytes.Cut(hdr, []byte{0})
		if !ok {
			return nil, fmt.Errorf("%w: a raw diff record has no path", ErrInvalidInput)
		}
		fields := strings.Split(string(line), " ")
		if len(fields) != 5 {
			return nil, fmt.Errorf("%w: a raw diff record has %d fields, want 5", ErrInvalidInput, len(fields))
		}
		path, tail, ok := bytes.Cut(after, []byte{0})
		if !ok {
			return nil, fmt.Errorf("%w: a raw diff path is not NUL terminated", ErrInvalidInput)
		}
		out = append(out, changedFileEntry{oldMode: fields[0], newMode: fields[1], oldOID: fields[2], newOID: fields[3],
			status: fields[4], path: string(path)})
		rest = tail
	}
	return out, nil
}

// objectReader classifies changed files against the repository's objects through one
// `git cat-file --batch-check`, which answers each object's type and size without reading
// its content. It starts lazily and is stopped by close.
type objectReader struct {
	ctx     context.Context
	cancel  context.CancelFunc
	root    string
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     *bufio.Reader
	stderr  bytes.Buffer
	started bool
	err     error
}

func newObjectReader(ctx context.Context, root string) *objectReader {
	ctx, cancel := context.WithCancel(ctx)
	return &objectReader{ctx: ctx, cancel: cancel, root: root}
}

// classify returns e's classification: changed, or a closed file reason with its cause.
// A secret path and a gitlink are excluded whatever the change did to them, a deletion
// included: a deleted .env or submodule pointer is exactly the case exclusion matters
// most (its diff shows the secret). Only an ordinary deletion stays changed.
func (o *objectReader) classify(e changedFileEntry) ChangedFile {
	c := ChangedFile{Path: e.path, Kind: govstore.KindChanged}
	switch {
	case redact.IsSecretPath(e.path):
		c.Kind, c.Detail = govstore.ReasonExcluded, "secret path"
	case e.newMode == "160000" || e.oldMode == "160000":
		c.Kind, c.Detail = govstore.ReasonExcluded, "submodule"
	case e.newMode == "" || e.newMode == "000000":
		// An ordinary deletion: the change's only version is its old side, which the diff
		// shows, so it is reviewable from the diff without reading anything at head.
	default:
		c.Kind, c.Detail = o.classifyBlob(e.newOID)
	}
	return c
}

// classifyBlob decides one head blob: unreadable when it is missing, corrupt or not a blob;
// oversized when it is over MaxReviewFileBytes; changed otherwise.
func (o *objectReader) classifyBlob(oid string) (kind, detail string) {
	obj, ok, err := o.checkOne(oid)
	if err != nil {
		o.err = err
		return govstore.ReasonUnreadable, "object read failed"
	}
	switch {
	case !ok:
		return govstore.ReasonUnreadable, "missing object"
	case obj.Type != "blob":
		return govstore.ReasonUnreadable, "not a file"
	case obj.Size > MaxReviewFileBytes:
		return govstore.ReasonOversized, fmt.Sprintf("%d bytes over %d", obj.Size, MaxReviewFileBytes)
	}
	return govstore.KindChanged, ""
}

// checkOne asks about one object id: its object when present, false when missing (which is
// also how Git reports a corrupt object it cannot unpack).
func (o *objectReader) checkOne(oid string) (gitdiff.Object, bool, error) {
	if err := o.start(); err != nil {
		return gitdiff.Object{}, false, err
	}
	if _, err := fmt.Fprintf(o.in, "%s\n", oid); err != nil {
		return gitdiff.Object{}, false, fmt.Errorf("cat-file --batch-check: %w", err)
	}
	line, err := o.out.ReadString('\n')
	if err != nil {
		return gitdiff.Object{}, false, fmt.Errorf("cat-file --batch-check: %w", err)
	}
	return parseObjectLine(strings.TrimSuffix(line, "\n"))
}

// parseObjectLine reads one `cat-file --batch-check` answer: "<oid> <type> <size>",
// "<oid> <type>" for a non-blob, or "<oid> missing".
func parseObjectLine(line string) (gitdiff.Object, bool, error) {
	fields := strings.Fields(line)
	if len(fields) >= 2 && fields[len(fields)-1] == "missing" {
		return gitdiff.Object{}, false, nil
	}
	if len(fields) < 2 {
		return gitdiff.Object{}, false, fmt.Errorf("unexpected cat-file answer %q", line)
	}
	obj := gitdiff.Object{Type: fields[1]}
	if obj.Type == "blob" {
		if len(fields) != 3 {
			return gitdiff.Object{}, false, fmt.Errorf("unexpected cat-file answer %q", line)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return gitdiff.Object{}, false, fmt.Errorf("unexpected cat-file size %q", line)
		}
		obj.Size = size
	}
	return obj, true, nil
}

// start starts the batch-check child on the first question.
func (o *objectReader) start() error {
	if o.started || o.err != nil {
		return o.err
	}
	o.started = true
	cmd := gitdiff.Command(o.ctx, o.root, gitdiff.ObjectArgs()...)
	cmd.Stderr = &o.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		o.err = err
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		o.err = err
		return err
	}
	if err := cmd.Start(); err != nil {
		o.err = err
		return err
	}
	o.cmd, o.in, o.out = cmd, in, bufio.NewReader(out)
	return nil
}

// close ends the child: it closes the child's stdin, cancels the context (which stops a Git
// held by a read that never answered), and waits it out. Its exit status is read only when
// no answer already reported a failure.
func (o *objectReader) close() {
	if o.cmd == nil {
		o.cancel()
		return
	}
	_ = o.in.Close()
	o.cancel()
	if err := o.cmd.Wait(); err != nil && o.err == nil {
		o.err = fmt.Errorf("git cat-file --batch-check: %w: %s", err, strings.TrimSpace(o.stderr.String()))
	}
}
