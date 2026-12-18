//! An in-process line diff (C-HUNKGROUND): the hunks between a file's HEAD blob and its
//! working-tree text, in the `-U0` form `gitdiff` parses from Git, so the working
//! changes map hunks onto symbols without `git diff`, a child that loads the whole
//! index (WS-RT18; `tests/gitindex_children.rs`).
//!
//! Lines end after each `\n` (a last line without one is a line, so a change of the
//! final newline changes the last line, as in Git). The common prefix and suffix are
//! trimmed, then Myers' greedy O((N+M)D) diff aligns the middle. Past
//! [`MAX_MIDDLE_LINES`] lines or [`MAX_EDITS`] edits the whole middle is one hunk: a
//! superset of the lines Git would mark, which the changeset's byte comparison narrows
//! again (an untouched symbol inside it compares equal and is left out).
//!
//! The alignment may differ from Git's where several are equally short (Git slides a
//! hunk by its indent heuristic); a hunk then shifts over lines equal on both sides,
//! which again only adds symbols the byte comparison leaves out.

use crate::gitdiff::Hunk;

/// The longest middle (old plus new lines, after trimming) Myers aligns.
pub const MAX_MIDDLE_LINES: usize = 20_000;
/// The most edits (deleted plus inserted lines) Myers looks for; its trace holds about
/// `MAX_EDITS^2` 4-byte entries (1 MB) at the bound.
pub const MAX_EDITS: usize = 500;

fn lines(text: &[u8]) -> Vec<&[u8]> {
    let mut out = Vec::new();
    let mut start = 0;
    for (i, &b) in text.iter().enumerate() {
        if b == b'\n' {
            out.push(&text[start..=i]);
            start = i + 1;
        }
    }
    if start < text.len() {
        out.push(&text[start..]);
    }
    out
}

/// The `-U0` hunks turning `old` into `new`, in order; empty when they are equal.
pub fn hunks(old: &[u8], new: &[u8]) -> Vec<Hunk> {
    let (a, b) = (lines(old), lines(new));
    let pre = a.iter().zip(&b).take_while(|(x, y)| x == y).count();
    let (a_mid, b_mid) = (&a[pre..], &b[pre..]);
    let suf = a_mid
        .iter()
        .rev()
        .zip(b_mid.iter().rev())
        .take_while(|(x, y)| x == y)
        .count();
    let (a_mid, b_mid) = (&a_mid[..a_mid.len() - suf], &b_mid[..b_mid.len() - suf]);
    if a_mid.is_empty() && b_mid.is_empty() {
        return Vec::new();
    }
    let aligned = !a_mid.is_empty() && !b_mid.is_empty();
    let spans = match aligned && a_mid.len() + b_mid.len() <= MAX_MIDDLE_LINES {
        true => myers(a_mid, b_mid, MAX_EDITS),
        false => None,
    }
    .unwrap_or_else(|| vec![(0, a_mid.len(), 0, b_mid.len())]);
    spans
        .into_iter()
        .map(|(i, la, j, lb)| {
            let (i, j) = (pre + i, pre + j);
            // Git's convention: a side with no lines starts at the line before the gap
            Hunk {
                old_start: (if la > 0 { i + 1 } else { i }) as u32,
                old_len: la as u32,
                new_start: (if lb > 0 { j + 1 } else { j }) as u32,
                new_len: lb as u32,
            }
        })
        .collect()
}

/// The changed spans `(a start, a len, b start, b len)` of a shortest edit script, or
/// None past `max_d` edits.
fn myers(a: &[&[u8]], b: &[&[u8]], max_d: usize) -> Option<Vec<(usize, usize, usize, usize)>> {
    let (n, m) = (a.len() as i64, b.len() as i64);
    let limit = (max_d as i64).min(n + m);
    let off = limit + 1;
    let mut v = vec![0i64; (2 * limit + 3) as usize];
    // trace[d]: v as step d starts (the furthest x per diagonal after d - 1 edits), over
    // the diagonals -d - 1..=d + 1, so diagonal k is at k + d + 1; stored as i32 (an x is
    // at most MAX_MIDDLE_LINES) to halve it
    let mut trace: Vec<Vec<i32>> = Vec::new();
    let mut end = None;
    'steps: for d in 0..=limit {
        let row = &v[(off - d - 1) as usize..=(off + d + 1) as usize];
        trace.push(row.iter().map(|&x| x as i32).collect());
        for k in (-d..=d).step_by(2) {
            let down = k == -d || (k != d && v[(off + k - 1) as usize] < v[(off + k + 1) as usize]);
            let mut x = match down {
                true => v[(off + k + 1) as usize],
                false => v[(off + k - 1) as usize] + 1,
            };
            let mut y = x - k;
            while x < n && y < m && a[x as usize] == b[y as usize] {
                x += 1;
                y += 1;
            }
            v[(off + k) as usize] = x;
            if x >= n && y >= m {
                end = Some(d);
                break 'steps;
            }
        }
    }
    let last = end?;
    // walk back from (n, m), collecting the matched (diagonal) line pairs
    let mut matched: Vec<(usize, usize)> = Vec::new();
    let (mut x, mut y) = (n, m);
    for d in (0..=last).rev() {
        let row = &trace[d as usize];
        let at = |k: i64| i64::from(row[(k + d + 1) as usize]);
        let k = x - y;
        let pk = match k == -d || (k != d && at(k - 1) < at(k + 1)) {
            true => k + 1,
            false => k - 1,
        };
        let px = at(pk);
        let py = px - pk;
        while x > px && y > py && x > 0 && y > 0 {
            x -= 1;
            y -= 1;
            matched.push((x as usize, y as usize));
        }
        x = px;
        y = py;
    }
    matched.reverse();
    let mut spans = Vec::new();
    let (mut i, mut j) = (0usize, 0usize);
    for (mi, mj) in matched {
        if mi > i || mj > j {
            spans.push((i, mi - i, j, mj - j));
        }
        i = mi + 1;
        j = mj + 1;
    }
    if i < a.len() || j < b.len() {
        spans.push((i, a.len() - i, j, b.len() - j));
    }
    Some(spans)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn h(old_start: u32, old_len: u32, new_start: u32, new_len: u32) -> Hunk {
        Hunk {
            old_start,
            old_len,
            new_start,
            new_len,
        }
    }

    fn text(lines: &[&str]) -> String {
        lines.iter().map(|l| format!("{l}\n")).collect()
    }

    #[test]
    fn equal_texts_have_no_hunks() {
        assert!(hunks(b"a\nb\n", b"a\nb\n").is_empty());
        assert!(hunks(b"", b"").is_empty());
    }

    // Each hunk is the one `git diff -U0` prints for the same texts.
    #[test]
    fn hunks_follow_gits_u0_form() {
        let base = text(&["a", "b", "c", "d", "e"]);
        // a changed line
        assert_eq!(
            hunks(base.as_bytes(), text(&["a", "B", "c", "d", "e"]).as_bytes()),
            [h(2, 1, 2, 1)]
        );
        // an insertion after line 2: the old side is the gap after line 2
        assert_eq!(
            hunks(
                base.as_bytes(),
                text(&["a", "b", "x", "y", "c", "d", "e"]).as_bytes()
            ),
            [h(2, 0, 3, 2)]
        );
        // a deletion of lines 3-4: the new side is the gap after line 2
        assert_eq!(
            hunks(base.as_bytes(), text(&["a", "b", "e"]).as_bytes()),
            [h(3, 2, 2, 0)]
        );
        // two separate edits are two hunks
        assert_eq!(
            hunks(base.as_bytes(), text(&["A", "b", "c", "d", "E"]).as_bytes()),
            [h(1, 1, 1, 1), h(5, 1, 5, 1)]
        );
        // an insertion at the top and a deletion at the end
        assert_eq!(
            hunks(base.as_bytes(), text(&["z", "a", "b", "c", "d"]).as_bytes()),
            [h(0, 0, 1, 1), h(5, 1, 5, 0)]
        );
        // the whole file added or removed
        assert_eq!(hunks(b"", base.as_bytes()), [h(0, 0, 1, 5)]);
        assert_eq!(hunks(base.as_bytes(), b""), [h(1, 5, 0, 0)]);
    }

    #[test]
    fn a_dropped_final_newline_changes_the_last_line() {
        assert_eq!(hunks(b"a\nb\n", b"a\nb"), [h(2, 1, 2, 1)]);
    }

    #[test]
    fn interleaved_edits_align_on_the_common_lines() {
        let old = text(&["1", "2", "3", "4", "5", "6", "7", "8"]);
        let new = text(&["1", "x", "3", "4", "y", "z", "6", "7", "8", "9"]);
        assert_eq!(
            hunks(old.as_bytes(), new.as_bytes()),
            [h(2, 1, 2, 1), h(5, 1, 5, 2), h(8, 0, 10, 1)]
        );
    }

    #[test]
    fn past_the_edit_bound_the_middle_is_one_hunk() {
        let old: String = (0..2 * MAX_EDITS).map(|i| format!("o{i}\n")).collect();
        let new: String = (0..2 * MAX_EDITS).map(|i| format!("n{i}\n")).collect();
        let (old, new) = (format!("top\n{old}bottom\n"), format!("top\n{new}bottom\n"));
        let n = 2 * MAX_EDITS as u32;
        assert_eq!(hunks(old.as_bytes(), new.as_bytes()), [h(2, n, 2, n)]);
    }

    // Every script the diff gives replays `old` into `new`.
    #[test]
    fn hunks_replay_old_into_new() {
        let cases = [
            ("abcabba", "cbabac"),
            ("xaxbxc", "abc"),
            ("", "abc"),
            ("abc", ""),
            ("aaaa", "aaab"),
            ("abcdefg", "gfedcba"),
        ];
        for (o, n) in cases {
            let old: String = o.chars().map(|c| format!("{c}\n")).collect();
            let new: String = n.chars().map(|c| format!("{c}\n")).collect();
            let (a, b) = (lines(old.as_bytes()), lines(new.as_bytes()));
            let mut out: Vec<&[u8]> = Vec::new();
            let mut i = 0usize;
            for hk in hunks(old.as_bytes(), new.as_bytes()) {
                let a_start = if hk.old_len > 0 {
                    hk.old_start as usize - 1
                } else {
                    hk.old_start as usize
                };
                let b_start = if hk.new_len > 0 {
                    hk.new_start as usize - 1
                } else {
                    hk.new_start as usize
                };
                out.extend(&a[i..a_start]);
                out.extend(&b[b_start..b_start + hk.new_len as usize]);
                i = a_start + hk.old_len as usize;
            }
            out.extend(&a[i..]);
            assert_eq!(out, b, "{o:?} -> {n:?}");
        }
    }
}
