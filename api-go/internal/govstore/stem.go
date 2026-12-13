package govstore

// Porter stemming for query terms (WS-N7). The memory_fts table is tokenized with
// 'porter unicode61 remove_diacritics 2', so FTS5 scores "cache", "caches" and
// "cached" as one term. The echo-proof recall discount subtracts a session's earlier
// query terms from the current one, and a string comparison would treat those forms as
// different terms: the discount would fire on a repeat that is the same query to FTS5.
// Stem maps a query term to the exact key FTS5's porter tokenizer assigns it, so the
// subtraction is by the terms the ranking can score.
//
// This is the classic Porter (1980) algorithm, the one SQLite's porter tokenizer
// implements (ext/fts5, porter.c). stem_test.go checks it against a live FTS5 index
// built by this module's SQLite driver, not against a copy of the table: a word list
// and the corpus's own terms must stem identically, or the discount's equality is
// wrong in a way no unit test of the algorithm alone would catch.
//
// unicode61 lowercases and removes diacritics before porter runs, so the input is
// folded first: NFD, then the combining marks dropped, which is what
// remove_diacritics(2) leaves. A letter with no decomposition (ß, æ, ø, đ, Greek, CJK)
// survives the fold and is stemmed byte-wise, as porter.c treats bytes beyond ASCII.

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// fold lowercases word and drops combining marks, as unicode61's remove_diacritics(2)
// does: NFD decomposition, then every mark is removed. A letter that is not a
// decomposable Latin letter with a mark (đ, ß, æ, ø, a Greek or a CJK letter) is kept,
// which is what the tokenizer keeps too.
func fold(word string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(word)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Stem returns the key FTS5's porter tokenizer uses for word: folded as above, then the
// Porter (1980) suffix steps. Words of two bytes or fewer are returned folded but
// unstemmed, as the reference does.
func Stem(word string) string {
	s := fold(word)
	p := porter{b: []byte(s)}
	p.k = len(p.b) - 1
	if p.k > 1 {
		p.step1ab()
		p.step1c()
		p.step2()
		p.step3()
		p.step4()
		p.step5()
	}
	return string(p.b[:p.k+1])
}

// porter is the suffix machine. b holds the word, k the index of its last byte.
type porter struct {
	b []byte
	k int
	j int
}

func (p *porter) cons(i int) bool {
	switch p.b[i] {
	case 'a', 'e', 'i', 'o', 'u':
		return false
	case 'y':
		if i == 0 {
			return true
		}
		return !p.cons(i - 1)
	}
	return true
}

// m is the number of consonant sequences in [0, j].
func (p *porter) m() int {
	n, i := 0, 0
	for {
		if i > p.j {
			return n
		}
		if !p.cons(i) {
			break
		}
		i++
	}
	i++
	for {
		for {
			if i > p.j {
				return n
			}
			if p.cons(i) {
				break
			}
			i++
		}
		i++
		n++
		for {
			if i > p.j {
				return n
			}
			if !p.cons(i) {
				break
			}
			i++
		}
		i++
	}
}

func (p *porter) vowelInStem() bool {
	for i := 0; i <= p.j; i++ {
		if !p.cons(i) {
			return true
		}
	}
	return false
}

func (p *porter) doubleC(j int) bool {
	if j < 1 || p.b[j] != p.b[j-1] {
		return false
	}
	return p.cons(j)
}

// cvc reports consonant-vowel-consonant at i, where the last consonant is not w, x, y.
func (p *porter) cvc(i int) bool {
	if i < 2 || !p.cons(i) || p.cons(i-1) || !p.cons(i-2) {
		return false
	}
	switch p.b[i] {
	case 'w', 'x', 'y':
		return false
	}
	return true
}

// ends reports whether the word ends in s and, when it does, leaves j on the byte
// before the suffix.
func (p *porter) ends(s string) bool {
	l := len(s)
	if l > p.k+1 || string(p.b[p.k-l+1:p.k+1]) != s {
		return false
	}
	p.j = p.k - l
	return true
}

func (p *porter) setto(s string) {
	p.b = append(p.b[:p.j+1], s...)
	p.k = p.j + len(s)
}

// r replaces the suffix with s when the stem has more than one consonant sequence.
func (p *porter) r(s string) {
	if p.m() > 0 {
		p.setto(s)
	}
}

func (p *porter) step1ab() {
	if p.b[p.k] == 's' {
		switch {
		case p.ends("sses"):
			p.k -= 2
		case p.ends("ies"):
			p.setto("i")
		case p.b[p.k-1] != 's':
			p.k--
		}
	}
	if p.ends("eed") {
		if p.m() > 0 {
			p.k--
		}
	} else if (p.ends("ed") || p.ends("ing")) && p.vowelInStem() {
		p.k = p.j
		switch {
		case p.ends("at"):
			p.setto("ate")
		case p.ends("bl"):
			p.setto("ble")
		case p.ends("iz"):
			p.setto("ize")
		case p.doubleC(p.k):
			p.k--
			switch p.b[p.k] {
			case 'l', 's', 'z':
				p.k++
			}
		case p.m() == 1 && p.cvc(p.k):
			p.setto("e")
		}
	}
}

func (p *porter) step1c() {
	if p.ends("y") && p.vowelInStem() {
		p.b[p.k] = 'i'
	}
}

func (p *porter) step2() {
	if p.k < 1 {
		return
	}
	switch p.b[p.k-1] {
	case 'a':
		if p.ends("ational") {
			p.r("ate")
		} else if p.ends("tional") {
			p.r("tion")
		}
	case 'c':
		if p.ends("enci") {
			p.r("ence")
		} else if p.ends("anci") {
			p.r("ance")
		}
	case 'e':
		if p.ends("izer") {
			p.r("ize")
		}
	case 'l':
		if p.ends("bli") {
			p.r("ble")
		} else if p.ends("alli") {
			p.r("al")
		} else if p.ends("entli") {
			p.r("ent")
		} else if p.ends("eli") {
			p.r("e")
		} else if p.ends("ousli") {
			p.r("ous")
		}
	case 'o':
		if p.ends("ization") {
			p.r("ize")
		} else if p.ends("ation") {
			p.r("ate")
		} else if p.ends("ator") {
			p.r("ate")
		}
	case 's':
		if p.ends("alism") {
			p.r("al")
		} else if p.ends("iveness") {
			p.r("ive")
		} else if p.ends("fulness") {
			p.r("ful")
		} else if p.ends("ousness") {
			p.r("ous")
		}
	case 't':
		if p.ends("aliti") {
			p.r("al")
		} else if p.ends("iviti") {
			p.r("ive")
		} else if p.ends("biliti") {
			p.r("ble")
		}
	case 'g':
		if p.ends("logi") {
			p.r("log")
		}
	}
}

func (p *porter) step3() {
	switch p.b[p.k] {
	case 'e':
		if p.ends("icate") {
			p.r("ic")
		} else if p.ends("ative") {
			p.r("")
		} else if p.ends("alize") {
			p.r("al")
		}
	case 'i':
		if p.ends("iciti") {
			p.r("ic")
		}
	case 'l':
		if p.ends("ical") {
			p.r("ic")
		} else if p.ends("ful") {
			p.r("")
		}
	case 's':
		if p.ends("ness") {
			p.r("")
		}
	}
}

func (p *porter) step4() {
	if p.k < 1 {
		return
	}
	switch p.b[p.k-1] {
	case 'a':
		if p.ends("al") {
			p.cut()
		}
	case 'c':
		if p.ends("ance") || p.ends("ence") {
			p.cut()
		}
	case 'e':
		if p.ends("er") {
			p.cut()
		}
	case 'i':
		if p.ends("ic") {
			p.cut()
		}
	case 'l':
		if p.ends("able") || p.ends("ible") {
			p.cut()
		}
	case 'n':
		if p.ends("ant") || p.ends("ement") || p.ends("ment") || p.ends("ent") {
			p.cut()
		}
	case 'o':
		switch {
		case p.ends("ion"):
			if p.j >= 0 && (p.b[p.j] == 's' || p.b[p.j] == 't') {
				p.cut()
			}
		case p.ends("ou"):
			p.cut()
		}
	case 's':
		if p.ends("ism") {
			p.cut()
		}
	case 't':
		if p.ends("ate") || p.ends("iti") {
			p.cut()
		}
	case 'u':
		if p.ends("ous") {
			p.cut()
		}
	case 'v':
		if p.ends("ive") {
			p.cut()
		}
	case 'z':
		if p.ends("ize") {
			p.cut()
		}
	}
}

// cut removes a matched suffix when the stem has more than one consonant sequence.
func (p *porter) cut() {
	if p.m() > 1 {
		p.k = p.j
	}
}

func (p *porter) step5() {
	p.j = p.k
	if p.b[p.k] == 'e' {
		switch a := p.m(); {
		case a > 1 || (a == 1 && !p.cvc(p.k-1)):
			p.k--
		}
	}
	if p.b[p.k] == 'l' && p.doubleC(p.k) && p.m() > 1 {
		p.k--
	}
}
