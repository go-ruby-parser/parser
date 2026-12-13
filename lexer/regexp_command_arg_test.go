package lexer

import (
	"errors"
	"testing"

	"github.com/go-ruby-parser/parser/token"
)

// altAt reports whether any token of src has an alternative regexp lexing.
func altAt(src string) bool {
	l := New(src)
	toks := l.Tokenize()
	for i := range toks {
		if l.HasAlt(i) {
			return true
		}
	}
	return false
}

func TestSlashAlternativeOnlyInTheSpcargPosition(t *testing.T) {
	for _, src := range []string{"p /ab/", "Foo /x/", "a.b /x/", "p /ab/.source"} {
		if !altAt(src) {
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
		if altAt(src) {
			t.Errorf("%q: alternative lexing kept, want none", src)
		}
	}
}

func TestRelexOpensARegexp(t *testing.T) {
	l := New("p /ab/i.size")
	toks := l.Tokenize()
	idx := -1
	for i := range toks {
		if l.HasAlt(i) {
			idx = i
		}
	}
	if idx < 0 || toks[idx].Type != token.SLASH {
		t.Fatalf("no alternative at a SLASH token: %d", idx)
	}
	rest, nl, err := l.Relex(idx)
	if err != nil || nl == nil {
		t.Fatalf("Relex = %v, %v", nl, err)
	}
	if rest[0].Type != token.REGEXP {
		t.Errorf("first token = %v, want REGEXP", rest[0].Type)
	}
	if rest[len(rest)-1].Type != token.EOF {
		t.Errorf("last token = %v, want EOF", rest[len(rest)-1].Type)
	}
}

func TestRelexUnterminated(t *testing.T) {
	l := New("p /ab")
	toks := l.Tokenize()
	for i := range toks {
		if l.HasAlt(i) {
			if _, _, err := l.Relex(i); !errors.Is(err, ErrUnterminatedRegexp) {
				t.Errorf("Relex err = %v, want ErrUnterminatedRegexp", err)
			}
			return
		}
	}
	t.Fatal("no alternative kept")
}
