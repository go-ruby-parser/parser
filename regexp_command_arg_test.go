package parser_test

import (
	"strings"
	"testing"

	"github.com/go-ruby-parser/parser"
	"github.com/go-ruby-parser/parser/ast"
)

// MRI 4.0.5 parse.y `case '/'` (IS_SPCARG): after a bareword that is not a local,
// a `/` with a space before and none after opens a regexp command argument.

func TestRegexpCommandArgOpens(t *testing.T) {
	for _, src := range []string{
		"p /ab/",
		"p /ab/.frozen?",
		"p /ab/.source",
		"p /ab/.source.size",
		"p /ab/ =~ \"xab\"",
		"puts /a/.match?(\"a\")",
		"p /ab/i.source, /a b/x.options",
		"def f(*a) a end\np f /ab/ , 3",
		"def f(a=1) a end\np f /2/",
		"puts /a#{1}b/.source",
		"Foo /x/",
		"obj.meth /x/",
	} {
		if _, err := parser.Parse(src); err != nil {
			t.Errorf("Parse(%q) = %v, want a regexp argument", src, err)
		}
	}
}

func TestRegexpCommandArgShape(t *testing.T) {
	call := parseOne(t, "p /ab/i").(*ast.Call)
	if len(call.Args) != 1 {
		t.Fatalf("args = %d, want 1", len(call.Args))
	}
	rx, ok := call.Args[0].(*ast.RegexpLit)
	if !ok {
		t.Fatalf("arg = %T, want *ast.RegexpLit", call.Args[0])
	}
	if rx.Source != "ab" || rx.Flags != "i" {
		t.Errorf("got %q/%q, want ab/i", rx.Source, rx.Flags)
	}
}

// Many regexp command arguments in one file stay linear (a relex re-lexes
// only up to the point where the old lexing is rejoined).
func TestRegexpCommandArgManyLines(t *testing.T) {
	const n = 8000
	prog, err := parser.Parse(strings.Repeat("p /ab/\n", n))
	if err != nil {
		t.Fatal(err)
	}
	if len(prog.Body) != n {
		t.Fatalf("statements = %d, want %d", len(prog.Body), n)
	}
	for i, st := range prog.Body {
		call, ok := st.(*ast.Call)
		if !ok || len(call.Args) != 1 {
			t.Fatalf("statement %d = %T, want a call with one argument", i, st)
		}
		if _, ok := call.Args[0].(*ast.RegexpLit); !ok {
			t.Fatalf("statement %d argument = %T, want *ast.RegexpLit", i, call.Args[0])
		}
	}
}

func TestRegexpCommandArgStaysDivision(t *testing.T) {
	for _, src := range []string{
		"x = 4; p x /2",
		"x = 4; p x / 2",
		"x = 4\np x/2",
		"x = 6; p(x /2)",
		"x = 8; p(x / 2); p x /2",
		"p 1 /2",
		"a = 1; a /2",
		"p /=",
	} {
		if _, err := parser.Parse(src); err != nil && src != "p /=" {
			t.Errorf("Parse(%q) = %v, want a division", src, err)
		}
	}
	prog, err := parser.Parse("x = 4; p x /2")
	if err != nil {
		t.Fatal(err)
	}
	call := prog.Body[1].(*ast.Call)
	if _, ok := call.Args[0].(*ast.RegexpLit); ok {
		t.Errorf("local x /2 parsed as a regexp, want division")
	}
}

func TestRegexpCommandArgAfterAnEarlierDivision(t *testing.T) {
	// The earlier `x /2` stays a division (x is a local); the later `p /ab/` and a
	// second `p /cd/` are still re-lexed as regexps, one after the other.
	prog, err := parser.Parse("x = 4\np x /2\np /ab/\np /cd/")
	if err != nil {
		t.Fatal(err)
	}
	if len(prog.Body) != 4 {
		t.Fatalf("statements = %d, want 4", len(prog.Body))
	}
	for i, want := range map[int]string{2: "ab", 3: "cd"} {
		rx, ok := prog.Body[i].(*ast.Call).Args[0].(*ast.RegexpLit)
		if !ok || rx.Source != want {
			t.Errorf("statement %d arg = %#v, want regexp %q", i, prog.Body[i], want)
		}
	}
}

func TestRegexpCommandArgUnterminated(t *testing.T) {
	// MRI: SyntaxError "unterminated regexp meets end of file".
	for _, src := range []string{
		"puts [1,2].map { |v| v }.size /1",
		"p /ab",
	} {
		if _, err := parser.Parse(src); err == nil {
			t.Errorf("Parse(%q) = no error, want unterminated regexp", src)
		}
	}
}
