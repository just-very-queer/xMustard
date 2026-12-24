// Package lazyre holds regular expressions compiled on first use.
//
// A package-level regexp.MustCompile runs at init and stays on the heap for the life of
// every process that links the package. The daemon links about 110 of them, most for
// output it may never see; compiled at init they were a third of its live heap. A
// *lazyre.Regexp costs its pattern and a sync.Once until something matches with it.
//
// A malformed pattern therefore panics at the first match, not at startup.
// TestEveryPatternCompiles compiles every lazyre.New in the module to keep that a
// build-time failure.
package lazyre

import (
	"regexp"
	"sync"
)

// Regexp is a regular expression compiled the first time it is used. It is safe for
// concurrent use. It has the methods of regexp.Regexp that this module calls.
type Regexp struct {
	pattern string
	once    sync.Once
	re      *regexp.Regexp
}

// New returns pattern, uncompiled.
func New(pattern string) *Regexp { return &Regexp{pattern: pattern} }

// Get compiles the pattern on the first call and returns it. It panics, as
// regexp.MustCompile does, when the pattern is malformed.
func (r *Regexp) Get() *regexp.Regexp {
	r.once.Do(func() { r.re = regexp.MustCompile(r.pattern) })
	return r.re
}

// The methods below are regexp.Regexp's, on the compiled pattern.

func (r *Regexp) String() string                             { return r.pattern }
func (r *Regexp) Match(b []byte) bool                        { return r.Get().Match(b) }
func (r *Regexp) MatchString(s string) bool                  { return r.Get().MatchString(s) }
func (r *Regexp) Find(b []byte) []byte                       { return r.Get().Find(b) }
func (r *Regexp) FindIndex(b []byte) []int                   { return r.Get().FindIndex(b) }
func (r *Regexp) FindString(s string) string                 { return r.Get().FindString(s) }
func (r *Regexp) FindStringIndex(s string) []int             { return r.Get().FindStringIndex(s) }
func (r *Regexp) FindSubmatch(b []byte) [][]byte             { return r.Get().FindSubmatch(b) }
func (r *Regexp) FindSubmatchIndex(b []byte) []int           { return r.Get().FindSubmatchIndex(b) }
func (r *Regexp) FindStringSubmatch(s string) []string       { return r.Get().FindStringSubmatch(s) }
func (r *Regexp) FindStringSubmatchIndex(s string) []int     { return r.Get().FindStringSubmatchIndex(s) }
func (r *Regexp) FindAllSubmatch(b []byte, n int) [][][]byte { return r.Get().FindAllSubmatch(b, n) }
func (r *Regexp) FindAllString(s string, n int) []string     { return r.Get().FindAllString(s, n) }
func (r *Regexp) FindAllStringIndex(s string, n int) [][]int { return r.Get().FindAllStringIndex(s, n) }
func (r *Regexp) FindAllStringSubmatch(s string, n int) [][]string {
	return r.Get().FindAllStringSubmatch(s, n)
}
func (r *Regexp) FindAllStringSubmatchIndex(s string, n int) [][]int {
	return r.Get().FindAllStringSubmatchIndex(s, n)
}
func (r *Regexp) ReplaceAllString(src, repl string) string {
	return r.Get().ReplaceAllString(src, repl)
}
func (r *Regexp) ReplaceAllStringFunc(src string, f func(string) string) string {
	return r.Get().ReplaceAllStringFunc(src, f)
}
func (r *Regexp) Split(s string, n int) []string { return r.Get().Split(s, n) }
