#!/usr/bin/env python3
"""Check that docs/STATUS.md's "In progress" section agrees with the merge history.

Every merge decision the section's own header makes is a rule here:

  * every workstream merged into the parity line after the v0.1.1 cut has a row;
  * every row names a commit that exists and belongs to the workstream it names;
  * no workstream is both merged and still listed under "On workstream branches".

Read-only: it runs git plumbing and parses one markdown file. Shas are compared by
prefix, so a checkout that abbreviates to 7 or 8 hex characters (or any other
length) reads the same.

Which merges are in scope. A landing is a merge whose branch is a workstream
branch whose destination is the parity line: `parity/ws-<id> into
feat/parity-v2|main|integration`, the no-destination `Merge branch 'parity/ws-<id>'`,
and the local `merge: ws-<id>|flk-<id> — <text>`. An `ap-` prefix is the
integration naming of the same branch. A merge of the mainline *into* a workstream
branch (a rule-4 re-merge) or of an unnamed slice is not a landing. Heading rows
that are not product workstreams — `rel-011` (the release merge-back) and
`ws-doc-*` (plan hygiene) — are exempt by name and pattern, each with the reason
its own plan row gives.

The window is every commit reachable from HEAD but not from the cut, so a landing
is found even when the first-parent chain passes through a fast-forwarded branch.
A workstream that landed without a merge of its own (WS-38c-b was fast-forwarded)
is documented by a first-parent commit whose subject names it.
"""
from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

STATUS = Path("docs/STATUS.md")
# The section describes workstreams merged into the parity line after the v0.1.1 cut;
# its own header says so. Merges below that cut are described in "What ships in
# v0.1.1" and "Measured" instead, and are out of scope here. Compared by prefix: this
# repository abbreviates to 8 characters, and a shorter checkout must still find it.
CUT = "09d2a1f"
# The branches a merge lands *into*.
MAINLINE = ("feat/parity-v2", "main", "integration")
# Merges that are not product workstreams and so have no STATUS.md row: the release
# merge-back, and the plan-hygiene WS-DOC rows (they change the plan, not the product).
NOT_WORKSTREAMS = {"rel-011"}
DOC_ROW = re.compile(r"^ws-doc-")
# A branch name after the `parity/` prefix and any `ap-` integration prefix: a
# workstream, or the release merge-back branch (which is recognised and then exempt).
WORKSTREAM = re.compile(r"^(?:(?:ws|flk)-[0-9a-z][0-9a-z-]*|rel-[0-9a-z][0-9a-z-]*)$")
DASHES = "—–-"


class CheckError(Exception):
    """The check cannot run: the checkout does not support what it needs."""


def git(*args: str) -> str:
    return subprocess.run(
        ["git", *args], check=True, capture_output=True, text=True
    ).stdout.strip()


def slug_of(ident: str) -> str:
    """WS-40a -> ws-40a, WS-CQ-01 -> ws-cq-01, WS-RT18 -> ws-rt18."""
    return "ws-" + ident.lower()


def landing_slug(subject: str) -> str | None:
    """The workstream a merge subject lands, or None when it is not a landing."""
    m = re.fullmatch(r"merge: parity/(\S+) into (\S+?)(?: \(.*\))?", subject)
    if m:
        branch, dest = m.group(1), m.group(2)
        if dest not in MAINLINE:
            return None
    else:
        m = re.fullmatch(r"[Mm]erge branch 'parity/([^']+)'(?: into (\S+))?", subject)
        if m:
            branch, dest = m.group(1), m.group(2)
            # No destination named is how a merge onto the checked-out mainline is
            # spelled; a named non-mainline destination is a rule-4 re-merge.
            if dest is not None and dest not in MAINLINE:
                return None
        else:
            m = re.fullmatch(
                rf"merge: ((?:ws|flk)-[0-9a-z][0-9a-z-]*) [{re.escape(DASHES)}] .*",
                subject,
            )
            if not m:
                return None
            name = m.group(1)
            return name if name.startswith("ws-") else "ws-" + name
    if branch.startswith("ap-"):
        branch = branch[3:]
    return branch if WORKSTREAM.match(branch) else None


_ANCESTRY: dict[tuple[str, str], bool] = {}


def is_ancestor(ancestor: str, descendant: str) -> bool:
    key = (ancestor, descendant)
    if key not in _ANCESTRY:
        _ANCESTRY[key] = (
            subprocess.run(
                ["git", "merge-base", "--is-ancestor", ancestor, descendant],
                capture_output=True,
            ).returncode
            == 0
        )
    return _ANCESTRY[key]


def exists(sha: str) -> bool:
    return (
        subprocess.run(
            ["git", "cat-file", "-e", f"{sha}^{{commit}}"], capture_output=True
        ).returncode
        == 0
    )


def window(cut: str = CUT) -> tuple[list[tuple[str, str]], str]:
    """(merge commits in the post-cut window, full cut sha), newest first.

    The window is every merge reachable from HEAD but not from the cut, plus the cut
    itself when it is a merge (the row for the workstream merged by the cut cites
    it). A checkout that does not contain the cut reports that as a diagnostic
    failure rather than dying inside next().
    """
    if not exists(cut):
        raise CheckError(
            f"cutoff commit {cut} is not in this checkout; the post-cut window "
            "cannot be established (shallow clone?)"
        )
    cut_full = git("rev-parse", f"{cut}^{{commit}}")
    if not is_ancestor(cut_full, "HEAD"):
        raise CheckError(
            f"cutoff commit {cut} is not an ancestor of HEAD; the post-cut window "
            "cannot be established (shallow clone, or history rewritten under it?)"
        )
    # `cut^..HEAD` includes the cut merge itself and excludes everything below it.
    lines = git("log", "--merges", "--format=%H %s", f"{cut_full}^..HEAD").splitlines()
    return [tuple(l.split(" ", 1)) for l in lines], cut_full


def landings(merges: list[tuple[str, str]]) -> dict[str, str]:
    """slug -> newest landing merge sha for every in-scope landing.

    When a row's trailer was merged twice (a re-merge after a revert), the later
    merge is the one a row must cite; it is identified as the one that is an
    ancestor of the other. Two independent merges for one slug is a history this
    check cannot order, and it fails rather than guess.
    """
    found: dict[str, list[str]] = {}
    for sha, subject in merges:
        slug = landing_slug(subject)
        if slug:
            found.setdefault(slug, []).append(sha)
    latest: dict[str, str] = {}
    for slug, shas in found.items():
        newest = shas[0]
        for sha in shas[1:]:
            if is_ancestor(newest, sha):
                newest = sha
            elif not is_ancestor(sha, newest):
                raise CheckError(
                    f"two independent landings of {slug} ({newest[:8]}, {sha[:8]}); "
                    "the check cannot say which one a row should cite"
                )
        latest[slug] = newest
    return latest


def demanded(landed: dict[str, str]) -> dict[str, str]:
    """The landings that must have a row: product workstreams only."""
    return {
        slug: sha
        for slug, sha in landed.items()
        if slug not in NOT_WORKSTREAMS and not DOC_ROW.match(slug)
    }


ROW = re.compile(r"- \*\*WS-([0-9A-Za-z-]+)\*\*(?: \(`([0-9a-f]{7,40})`\))?:")


def parse_rows(body: str) -> list[tuple[str, str | None]]:
    """The merged-list rows in one block of markdown, as (id, sha or None)."""
    rows = []
    for line in body.splitlines():
        # 7 to 40 hex characters: the header commits to a commit that landed the
        # workstream, not to the checkout's abbreviation length.
        m = ROW.match(line)
        if m:
            rows.append((m.group(1), m.group(2)))
    return rows


def section_rows(text: str) -> list[tuple[str, str | None]]:
    """The merged list's rows, parsed from between the section's two headings."""
    start = text.index("**Merged into `feat/parity-v2`")
    end = text.index("**On workstream branches", start)
    return parse_rows(text[start:end])


def belongs(sha: str, merge: str) -> bool:
    """Whether `sha` came into the history through `merge` and not its mainline side.

    That is the definition of "this merge landed it": contained in the merge, not
    in the merge's first parent. A later merge of another workstream contains it
    through its first parent, so it is not credited twice.
    """
    if not is_ancestor(sha, merge):
        return False
    first_parent = git("rev-parse", f"{merge}^1")
    return not is_ancestor(sha, first_parent)


_FIRST_PARENT: set[str] | None = None


def first_parent_shas() -> set[str]:
    """Full shas of the first-parent chain, as a set."""
    global _FIRST_PARENT
    if _FIRST_PARENT is None:
        _FIRST_PARENT = set(git("rev-list", "--first-parent", "HEAD").splitlines())
    return _FIRST_PARENT


def on_first_parent(sha: str) -> bool:
    return git("rev-parse", f"{sha}^{{commit}}") in first_parent_shas()


def check(text: str, merges: list[tuple[str, str]], cut_full: str) -> list[str]:
    """Every rule the section must satisfy, as a list of failure messages."""
    rows = section_rows(text)
    errors: list[str] = []
    landed = landings(merges)
    merged = demanded(landed)

    unmerged = text[text.index("**On workstream branches"):]
    unmerged = unmerged[: unmerged.index("**Planned")]
    listed = {slug_of(i) for i in re.findall(r"\*\*WS-([0-9A-Za-z-]+)\*\*", unmerged)}
    # A workstream already merged must not still be listed as unmerged. One that has
    # not merged is legitimate there: that is what the list is for.
    stale = sorted(listed & set(merged))
    if stale:
        errors.append(f"still listed as unmerged: {', '.join(stale)}")

    documented: set[str] = set()
    for ident, sha in rows:
        ident_slug = slug_of(ident)
        if sha is None:
            errors.append(f"WS-{ident} has no merge sha")
            continue
        if not exists(sha):
            errors.append(f"WS-{ident} cites {sha}, which is no commit in this checkout")
            continue
        # The family a row may document: its own slug, or a sibling branch (WS-40c
        # covering ws-40c-a and ws-40c-c), or a parent whose own row is absent.
        family = [s for s in merged if s == ident_slug or s.startswith(ident_slug + "-")]
        own = [s for s in family if belongs(sha, merged[s])]
        if own:
            documented.update(own)
            continue
        # A workstream can also land by fast-forward or by an ordinary push, with no
        # merge to name: WS-38c-b, WS-RT18b and WS-44a did. Its first-parent commit's
        # subject names it, and that is the only evidence the history gives, so the
        # row cites the commit itself.
        if on_first_parent(sha) and ident_slug in git(
            "log", "-1", "--format=%s", sha
        ).lower():
            documented.add(ident_slug)
            continue
        # The commit belongs to some other workstream: name it, so the message is
        # actionable, and report it.
        elsewhere = sorted(s for s, m in merged.items() if belongs(sha, m))
        errors.append(
            f"WS-{ident} cites {sha}, which "
            + (
                f"landed as {', '.join(elsewhere)}"
                if elsewhere
                else "is not a post-cut landing on the parity line"
            )
            + ", not this workstream's own"
        )

    uncovered = sorted(s for s in merged if s not in documented)
    if uncovered:
        errors.append(f"merged but no row in the section: {', '.join(uncovered)}")

    for line in ("This is not a parity claim",):
        if line not in text:
            errors.append(f"missing required sentence: {line!r}")

    for link in re.findall(r"\]\((benchmarks/[^)]+)\)", text):
        if not (STATUS.parent / link).is_file():
            errors.append(f"benchmark link does not resolve: {link}")
    return errors


def self_test(text: str, merges: list[tuple[str, str]], cut_full: str) -> int:
    """Each rule, broken on purpose, must be reported. Nothing else may be."""
    base = section_rows(text)
    if not base:
        print("FAIL self-test: the real section parsed no rows", file=sys.stderr)
        return 1
    ident, sha = next((i, s) for i, s in base if s)

    start = text.index("**On workstream branches")
    end = text.index("**Planned", start)
    unmerged_block = text[start:end]
    landed = landings(merges)

    # The row a case mutates must be one whose removal is demanded, or "a row
    # dropped" proves nothing.
    demanded_ids = [
        i for i, s in base if s and slug_of(i) in demanded(landed)
    ]
    drop = demanded_ids[0] if demanded_ids else ident
    drop_sha = next(s for i, s in base if i == drop)

    cases = [
        ("a row dropped from the merged list",
         lambda t: t.replace(f"- **WS-{drop}** (`{drop_sha}`)", "- (removed)", 1),
         "merged but no row in the section"),
        ("a row citing a commit that is not in this checkout",
         lambda t: t.replace(f"- **WS-{ident}** (`{sha}`)", f"- **WS-{ident}** (`{'0' * 7}`)", 1),
         f"WS-{ident} cites"),
        ("a row with no sha",
         lambda t: t.replace(f"- **WS-{ident}** (`{sha}`)", f"- **WS-{ident}**", 1),
         f"WS-{ident} has no merge sha"),
        ("a merged row still listed as unmerged",
         lambda t: t.replace(unmerged_block, unmerged_block + f"- **WS-{ident}** (`parity/ws-{ident.lower()}`)\n\n", 1),
         f"still listed as unmerged: ws-{ident.lower()}"),
        ("the parity claim removed",
         lambda t: t.replace("This is not a parity claim.", "This is a parity claim.", 1),
         "missing required sentence"),
        ("a benchmark link that resolves to nothing",
         lambda t: t + "\n[gone](benchmarks/does-not-exist.md)\n",
         "benchmark link does not resolve"),
    ]
    if check(text, merges, cut_full):
        print("FAIL self-test: the real document does not pass its own check", file=sys.stderr)
        return 1
    # A row for a workstream that has not merged belongs in the unmerged list, so
    # listing one must NOT be reported. Without this the check would reject every
    # active branch and still pass this self-test.
    active = text.replace(
        unmerged_block,
        unmerged_block + "- **WS-NOTMERGED** (`parity/ws-notmerged`)\n\n",
        1,
    )
    if check(active, merges, cut_full):
        print(
            "FAIL self-test: listing a not-yet-merged workstream was reported",
            file=sys.stderr,
        )
        return 1
    # A landing that needs no STATUS.md row must not be demanded. The real history
    # carries both an exempt name (rel-011) and an exempt pattern (ws-doc-*), so the
    # exemption is exercised against the real history rather than by injection.
    if "rel-011" not in landed or not any(DOC_ROW.match(s) for s in landed):
        print(
            "FAIL self-test: the real history carries no exempt landing to test",
            file=sys.stderr,
        )
        return 1
    # Rows at more than one sha length must parse. This repository abbreviates to
    # 8 characters today; a 7-character-only regex silently skipped the 8-character
    # rows in the real document. The rule is exercised against whichever lengths the
    # document actually carries, and the parser is proven against a pinned fixture at
    # both lengths so the multi-length claim survives a checkout that abbreviates to 7.
    lengths = {len(s) for _, s in base if s}
    fixture = "- **WS-1** (`abcdef1`): seven.\n- **WS-2** (`abcdef12`): eight."
    parsed = parse_rows(fixture)
    if [x for x in parsed if x[1]] != [("1", "abcdef1"), ("2", "abcdef12")]:
        print(
            "FAIL self-test: the row parser does not read both sha lengths",
            file=sys.stderr,
        )
        return 1
    if not lengths & {7, 8}:
        print(
            "FAIL self-test: no 8-character row parsed from the real document",
            file=sys.stderr,
        )
        return 1
    # A merge of the mainline *into* a workstream branch is not a landing and must
    # not be demanded (this is the shape that hid the missing rows before).
    remerge = merges + [("0" * 40, "merge: feat/parity-v2 into parity/ws-99 (rule 4)")]
    if any("ws-99" in e for e in check(text, remerge, cut_full)):
        print(
            "FAIL self-test: a rule-4 re-merge was treated as a landing",
            file=sys.stderr,
        )
        return 1
    # And an injected product workstream with no row must still be demanded.
    injected = merges + [("0" * 40, "merge: parity/ws-99 into feat/parity-v2")]
    if not any("ws-99" in e for e in check(text, injected, cut_full)):
        print(
            "FAIL self-test: an injected unlisted workstream was not demanded",
            file=sys.stderr,
        )
        return 1
    # An integration slice with no workstream id is out of scope, not demanded.
    slice_merge = merges + [("0" * 40, "merge: parity/ap-fix-elsewhere into integration (a slice)")]
    if any("elsewhere" in e or "ap-fix" in e for e in check(text, slice_merge, cut_full)):
        print(
            "FAIL self-test: an integration slice was demanded a row",
            file=sys.stderr,
        )
        return 1
    # A checkout whose window does not reach the cutoff must say so, not raise.
    try:
        window(cut="deadbee")
    except CheckError:
        pass
    else:
        print(
            "FAIL self-test: a missing cutoff did not raise CheckError",
            file=sys.stderr,
        )
        return 1
    failures = []
    for name, break_it, want in cases:
        errors = check(break_it(text), merges, cut_full)
        if not any(want in e for e in errors):
            failures.append(f"{name}: expected {want!r}, got {errors or 'no error'}")
    if failures:
        for f in failures:
            print(f"FAIL self-test {f}", file=sys.stderr)
        return 1
    checks = len(cases) + 6
    print(f"SELF-TEST OK {checks} rules, each caught when broken")
    return 0


def main() -> int:
    text = STATUS.read_text()
    rows = section_rows(text)
    merges, cut_full = window()
    if "--self-test" in sys.argv:
        return self_test(text, merges, cut_full)
    errors = check(text, merges, cut_full)
    if errors:
        for e in errors:
            print(f"FAIL {e}", file=sys.stderr)
        return 1
    print(
        f"OK {len(rows)} merged rows, {len(demanded(landings(merges)))} post-cut "
        "workstream merges, all shas agree"
    )
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except CheckError as exc:
        print(f"CHECK-CANNOT-RUN {exc}", file=sys.stderr)
        sys.exit(2)
