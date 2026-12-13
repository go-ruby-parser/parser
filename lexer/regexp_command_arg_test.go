package lexer

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/go-ruby-parser/parser/token"
)

// altIdx returns the index of the first token of src with an alternative
// regexp lexing, or -1.
func altIdx(l *Lexer, toks []token.Token) int {
	for i, t := range toks {
		if l.HasAlt(t) {
			return i
		}
	}
	return -1
}

func TestSlashAlternativeOnlyInTheSpcargPosition(t *testing.T) {
	for _, src := range []string{"p /ab/", "Foo /x/", "a.b /x/", "p /ab/.source"} {
		l := New(src)
		if altIdx(l, l.Tokenize()) < 0 {
			t.Errorf("%q: no alternative lexing kept, want one", src)
		}
	}
	for _, src := range []string{
		"p/ab/",           // no space before
		"p / ab",          // space after
		"p /\tab",         // tab after
		"p /\nab",         // newline after
		"p /=",            // /= is op-assign
		"p /",             // end of input after
		"1 /2",            // previous token is a number
		"(p) /2",          // previous token is a paren
		"[1] /2",          // previous token is a bracket
		"def p /x",        // method name just read
		"p = 1 /2",        // after an operator the state is begin
		"if /x/ then end", // after a keyword the state is begin
	} {
		l := New(src)
		if altIdx(l, l.Tokenize()) >= 0 {
			t.Errorf("%q: alternative lexing kept, want none", src)
		}
	}
}

func TestRelexOpensARegexp(t *testing.T) {
	l := New("p /ab/i.size\nq 1")
	toks := l.Tokenize()
	idx := altIdx(l, toks)
	if idx < 0 || toks[idx].Type != token.SLASH {
		t.Fatalf("no alternative at a SLASH token: %d", idx)
	}
	out, err := l.Relex(toks, idx)
	if err != nil {
		t.Fatal(err)
	}
	if out[idx].Type != token.REGEXP || out[idx].Lit != "ab" || out[idx].Flags != "i" {
		t.Errorf("token = %+v, want REGEXP ab/i", out[idx])
	}
	if out[len(out)-1].Type != token.EOF || len(l.fps) != len(out) {
		t.Errorf("stream/fingerprints out of step: %d tokens, %d fingerprints", len(out), len(l.fps))
	}
}

// An interpolated regexp leaves the lexer inside the interpolation for a few
// tokens; those states are never taken for a convergence point.
func TestRelexThroughAnInterpolation(t *testing.T) {
	l := New("p /a#{1 + 2}b/.source, \"x#{3 + 4}y\", %W[a#{5}b c]\nq 1")
	toks := l.Tokenize()
	idx := altIdx(l, toks)
	if idx < 0 {
		t.Fatal("no alternative kept")
	}
	out, err := l.Relex(toks, idx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out {
		if o.Type == token.SLASH {
			t.Errorf("a SLASH is left after the relex: %+v", o)
		}
	}
	if len(l.fps) != len(out) || out[len(out)-1].Type != token.EOF {
		t.Errorf("stream/fingerprints out of step: %d tokens, %d fingerprints", len(out), len(l.fps))
	}
}

func TestRelexUnterminated(t *testing.T) {
	l := New("p /ab")
	toks := l.Tokenize()
	idx := altIdx(l, toks)
	if idx < 0 {
		t.Fatal("no alternative kept")
	}
	if _, err := l.Relex(toks, idx); !errors.Is(err, ErrUnterminatedRegexp) {
		t.Errorf("Relex err = %v, want ErrUnterminatedRegexp", err)
	}
}

// A relex stops where the old lexing's state is met again, so the work of one
// call does not grow with the rest of the file, and the many relexes of a file
// of regexp arguments stay linear.
func TestRelexStopsWhereTheOldStateIsMet(t *testing.T) {
	const n = 3000
	src := strings.Repeat("p /ab/\n", n)
	l := New(src)
	toks := l.Tokenize()
	for i := 0; i < n; i++ {
		idx := -1
		for j := i; j < len(toks); j++ { // the next unresolved `/` is at most a few tokens on
			if l.HasAlt(toks[j]) && toks[j].Type == token.SLASH {
				idx = j
				break
			}
		}
		if idx < 0 {
			t.Fatalf("relex %d: no alternative left", i)
		}
		var err error
		if toks, err = l.Relex(toks, idx); err != nil {
			t.Fatal(err)
		}
	}
	if len(l.fps) != len(toks) {
		t.Errorf("%d tokens, %d fingerprints", len(toks), len(l.fps))
	}
	for _, tk := range toks {
		if tk.Type == token.SLASH {
			t.Fatal("a division token is left")
		}
	}
}

// One relex in a file of 3000 regexp lines allocates a few dozen objects when it
// stops at the first token it shares with the old lexing, and one per token of
// the rest of the file (tens of thousands, 9 million with the snapshots) when
// it does not.
func TestRelexAllocationsDoNotGrowWithTheFile(t *testing.T) {
	l := New(strings.Repeat("p /ab/\n", 3000))
	toks := l.Tokenize()
	idx := altIdx(l, toks)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := l.Relex(toks, idx); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.Mallocs - before.Mallocs; n > 200 {
		t.Errorf("one Relex made %d allocations, want a bound independent of the file", n)
	}
}

// Whatever the source, the relexed stream is the one a full re-lexing from the
// snapshot gives: stopping early must not change the tokens.
func TestRelexEqualsAFullRelex(t *testing.T) {
	for _, src := range []string{
		"p /ab/\nq 1",
		"p /a/, \"x#{ p /b/ }y\", 3\n",
		"\"#{p /{/ }\"\nq /}/",
		"\"#{\"#{p /{/ }\"}\"\n",
		"p /a/; x = <<EOS\nline #{1}\nEOS\np /b/\n",
		"p /a/, %W[a#{ q /b/ } c], %q(z)\np /c/ + 1\n",
		"foo /x/ do |a| a / 2 end\n",
	} {
		l := New(src)
		toks := l.Tokenize()
		idx := altIdx(l, toks)
		if idx < 0 {
			t.Fatalf("%q: no alternative kept", src)
		}
		full := *l.snaps[slashKey{toks[idx].Line, toks[idx].Col}]
		full.interpBraces = append([]int(nil), full.interpBraces...)
		full.pending = append([]token.Token(nil), full.pending...)
		want := append([]token.Token(nil), toks[:idx]...)
		for {
			tk := full.next()
			want = append(want, tk)
			if tk.Type == token.EOF {
				break
			}
		}
		got, err := l.Relex(toks, idx)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%q: %d tokens, want %d", src, len(got), len(want))
		}
		for i := range got {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("%q: token %d = %+v, want %+v", src, i, got[i], want[i])
			}
		}
	}
}

// A state with a heredoc value or an interpolation open is never a rejoining
// point, even when it equals the old one field for field: the open slices are
// not part of the comparison.
func TestSameStateAtRefusesAnOpenState(t *testing.T) {
	l := New("p /ab/\nq 1")
	toks := l.Tokenize()
	i := len(toks) - 2
	fp := l.fps[i]
	fp.clean = true
	l.fps[i] = fp
	if got := l.sameStateAt(toks, 0, toks[i], fp); got != i {
		t.Fatalf("clean equal state: got %d, want %d", got, i)
	}
	fp.clean = false
	l.fps[i] = fp
	if got := l.sameStateAt(toks, 0, toks[i], fp); got != -1 {
		t.Errorf("open equal state: got %d, want -1", got)
	}
}

func TestSpliceShapes(t *testing.T) {
	cases := []struct {
		s        []int
		from, to int
		mid      []int
		want     []int
	}{
		{[]int{1, 2, 3, 4}, 1, 3, []int{9}, []int{1, 9, 4}},                              // shrinks, in place
		{[]int{1, 2, 3, 4}, 1, 2, []int{8, 9}, []int{1, 8, 9, 3, 4}},                     // grows past the capacity
		{append(make([]int, 0, 8), 1, 2, 3, 4), 1, 2, []int{8, 9}, []int{1, 8, 9, 3, 4}}, // grows in place
		{[]int{1, 2, 3}, 1, 2, []int{7}, []int{1, 7, 3}},                                 // same length
	}
	for i, c := range cases {
		got := splice(c.s, c.from, c.to, c.mid)
		if len(got) != len(c.want) {
			t.Fatalf("case %d: got %v want %v", i, got, c.want)
		}
		for k := range got {
			if got[k] != c.want[k] {
				t.Fatalf("case %d: got %v want %v", i, got, c.want)
			}
		}
	}
}
