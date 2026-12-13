// Package lexer turns source bytes into tokens.
//
// Phase 0 carries the seeds of MRI's stateful lexer — SpaceBefore on every
// token and a lexState field — without yet exercising the hard cases (regex vs
// division, heredocs, interpolation). Those land in later phases (plan §10);
// the state plumbing is here from the start so they slot in without a rewrite.
package lexer

import (
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-ruby-parser/parser/token"
)

// lexState mirrors MRI's EXPR_* family. Phase 0 only distinguishes "a value /
// operand may come next" (begin) from "a value just ended" (end); future
// phases add the rest to disambiguate ambiguous characters.
type lexState int

const (
	exprBegin lexState = iota // expecting an operand (start of expression)
	exprEnd                   // just finished an operand
)

type Lexer struct {
	src   []byte
	pos   int
	line  int
	col   int
	state lexState
	// interpBraces tracks open '{' counts per active string interpolation, so a
	// '}' that closes an interpolation is distinguished from a hash/block brace.
	interpBraces []int
	// pending holds tokens produced ahead of the cursor (a heredoc value is lexed
	// where `<<ID` appears, then drained before the rest of the line continues).
	pending []token.Token
	// htResume, when > 0, is where the cursor jumps after the current line's
	// newline: past the heredoc body lines consumed out of band (and the start of
	// the next heredoc's body when several share a line). htLines counts the
	// source lines those bodies span, to keep l.line correct after the jump.
	htResume int
	htLines  int
	// prevType is the type of the last token next() returned, used to recognise a
	// trailing-operator line continuation (a line ending in an infix operator
	// joins the next line, as MRI does).
	prevType token.Type
	// prevBinary records whether the last token was an ambiguous operator
	// (`|`/`&`/`^`/`<<`) lexed in binary (after-a-value) position. Only then does a
	// trailing one continue the line; in operand position those open a block-param
	// list, a block-pass, a heredoc, or a pattern pin instead.
	prevBinary bool
	// prevFname records whether the last token stood in a method-NAME position —
	// after `def`, or after `.`/`&.`/`::` (see atMethodName). A reserved word there
	// is a method name, not the operator it usually spells, so a line ending in it
	// does not continue: `def in`⏎`in_loc.slice` and `def then`⏎`…` (both in
	// prism/node.rb) are a `def` whose body starts on the next line, where a
	// statement-position `in`⏎`PATTERN` is one clause spanning two lines.
	prevFname bool
	// pendingBinary is set within lexToken when the token being emitted is an
	// ambiguous operator in binary position; next() latches it into prevBinary.
	pendingBinary bool
	// inFitemList is set after `alias`/`undef` until the next newline: in that span
	// a trailing operator names a method (`alias eql? ==`⏎`def …`) rather than
	// continuing the line, so operator line-continuation is suppressed.
	inFitemList bool
	// defNamePending is set after `def` (and re-armed after the `.` of a `def
	// recv.name` form) until the method name is read, so a `=` that hugs that name
	// is recognised as a setter-method terminator (`def x=`) rather than an
	// assignment operator. A setter `=` does not continue the line, so a body that
	// begins on the next line (`def x=`⏎`  foo do … end`) is not mis-read as a
	// paren-less parameter list.
	defNamePending bool
	// defNameJustRead is set for exactly the one token following the def method
	// name, so a `=` hugging that name (and only there) is the setter terminator.
	defNameJustRead bool
	// setterAssign marks the just-emitted `=` as such a setter terminator; next()
	// latches it so the newline after it is not suppressed as a continuation.
	setterAssign        bool
	pendingSetterAssign bool

	// snaps holds, per `/` token position (line, column), a copy of the lexer
	// taken just before a `/` that MRI's IS_SPCARG would read as a regexp
	// argument (`p /ab/`) whenever the preceding bareword is NOT a local
	// variable. The lexer cannot know that — the parser owns the scopes — so it
	// lexes the `/` as division and keeps the alternative here; Relex re-lexes
	// from it when the parser decides the name is a method (parse.y v4.0.5
	// 11046-11063: `case '/'`). The map is shared by the snapshots and the
	// re-lexing, which overwrite or delete the entry of every `/` they lex.
	snaps map[slashKey]*Lexer
	// fps holds, per token returned by Tokenize, the lexer state just after it
	// (see Relex, which stops re-lexing where the state matches the old one).
	fps []fingerprint
	// forceRegexp makes a snapshot lex its `/` as a regexp opener.
	forceRegexp bool
	// unterminated is set by lexRegexp when the source ended before the closing `/`.
	unterminated bool
}

// ErrUnterminatedRegexp is returned by Relex when the regexp argument has no
// closing delimiter: MRI refuses such a program ("unterminated regexp meets end
// of file"), where lexing it as division would silently accept it.
var ErrUnterminatedRegexp = errors.New("unterminated regexp meets end of file; expected a closing delimiter")

// slashKey is the source position of a `/` token (its Line and Col).
type slashKey struct{ line, col int }

// fingerprint is the lexer state just after a token: everything the lexing of
// the rest of the source depends on. clean is false while a heredoc value or an
// interpolation is open, whose slices are not compared.
type fingerprint struct {
	pos, line, col, htResume, htLines                                                 int
	state                                                                             lexState
	prevType                                                                          token.Type
	prevBinary, prevFname, inFitemList, defNamePending, defNameJustRead, setterAssign bool
	clean                                                                             bool
}

func (l *Lexer) fingerprint() fingerprint {
	return fingerprint{
		pos: l.pos, line: l.line, col: l.col, htResume: l.htResume, htLines: l.htLines,
		state: l.state, prevType: l.prevType, prevBinary: l.prevBinary, prevFname: l.prevFname,
		inFitemList: l.inFitemList, defNamePending: l.defNamePending,
		defNameJustRead: l.defNameJustRead, setterAssign: l.setterAssign,
		clean: len(l.pending) == 0 && len(l.interpBraces) == 0,
	}
}

// HasAlt reports whether tok is a `/` that could instead open a regexp literal
// argument (see snaps).
func (l *Lexer) HasAlt(tok token.Token) bool {
	_, ok := l.snaps[slashKey{tok.Line, tok.Col}]
	return ok
}

// Relex re-lexes the source from the `/` token at toks[idx] as the opening of
// a regexp literal and returns the token stream with that part replaced. Call it
// only when HasAlt(toks[idx]); toks must be the stream this lexer produced (or
// the result of an earlier Relex). The re-lexing stops as soon as the lexer is
// in the same state, at the same token, as the old lexing was, and the old
// tokens from there on are kept: re-lexing the whole rest of the source for each
// call would make a file of many `p /x/` lines quadratic.
func (l *Lexer) Relex(toks []token.Token, idx int) ([]token.Token, error) {
	c := *l.snaps[slashKey{toks[idx].Line, toks[idx].Col}]
	c.interpBraces = append([]int(nil), c.interpBraces...)
	c.pending = append([]token.Token(nil), c.pending...)
	var mid []token.Token
	var midFps []fingerprint
	end := len(toks) // the old tokens [idx, end) are replaced by mid
	for {
		t := c.next()
		if c.unterminated {
			return nil, ErrUnterminatedRegexp
		}
		fp := c.fingerprint()
		mid = append(mid, t)
		midFps = append(midFps, fp)
		if t.Type == token.EOF {
			break
		}
		if j := l.sameStateAt(toks, idx+1, t, fp); j >= 0 {
			end = j + 1
			break
		}
	}
	l.fps = splice(l.fps, idx, end, midFps)
	return splice(toks, idx, end, mid), nil
}

// sameStateAt returns the index, from lo on, of the old token that is t at the
// same position with the same lexer state after it, or -1.
func (l *Lexer) sameStateAt(toks []token.Token, lo int, t token.Token, fp fingerprint) int {
	if !fp.clean {
		return -1
	}
	n := len(toks) - lo
	i := lo + sort.Search(n, func(k int) bool {
		o := toks[lo+k]
		return o.Line > t.Line || o.Line == t.Line && o.Col >= t.Col
	})
	if i < len(toks) && toks[i].Line == t.Line && toks[i].Col == t.Col && toks[i].Type == t.Type && l.fps[i] == fp {
		return i
	}
	return -1
}

// splice replaces s[from:to] by mid, in place when the capacity allows it.
func splice[T any](s []T, from, to int, mid []T) []T {
	n := from + len(mid) + len(s) - to
	if n > cap(s) {
		out := make([]T, n, n+n/4)
		copy(out, s[:from])
		copy(out[from:], mid)
		copy(out[from+len(mid):], s[to:])
		return out
	}
	tail := len(s) - to
	if n > len(s) {
		s = s[:n]
	}
	copy(s[from+len(mid):from+len(mid)+tail], s[to:to+tail])
	copy(s[from:], mid)
	return s[:n]
}

// snapshot records the alternative lexing of the `/` about to be lexed.
func (l *Lexer) snapshot(pos, line, col, slashLine, slashCol int) {
	c := *l
	c.interpBraces = append([]int(nil), l.interpBraces...)
	c.pending = append([]token.Token(nil), l.pending...)
	c.fps = nil
	c.pos, c.line, c.col = pos, line, col
	c.state = exprBegin
	c.forceRegexp = true
	if l.snaps == nil {
		l.snaps = make(map[slashKey]*Lexer)
		c.snaps = l.snaps
	}
	l.snaps[slashKey{slashLine, slashCol}] = &c
}

// slashAmbiguous reports whether the `/` at the cursor is in MRI's IS_SPCARG
// position: right after a bareword (IDENT or CONST — EXPR_ARG/CMDARG), with a
// space before and none after, and not the `/=` operator (parse.y checks that
// first). Whether the bareword is a local variable decides the rest; see snaps.
func (l *Lexer) slashAmbiguous(spaceBefore bool) bool {
	if l.state != exprEnd || !spaceBefore || l.defNameJustRead {
		return false
	}
	if l.prevType != token.IDENT && l.prevType != token.CONST {
		return false
	}
	switch l.peek2() {
	case ' ', '\t', '\n', '\r', '=', 0:
		return false
	}
	return true
}

func New(src string) *Lexer {
	return &Lexer{src: []byte(src), line: 1, col: 0, state: exprBegin}
}

func (l *Lexer) peek() byte {
	if l.pos >= len(l.src) {
		return 0
	}
	return l.src[l.pos]
}

func (l *Lexer) peek2() byte {
	if l.pos+1 >= len(l.src) {
		return 0
	}
	return l.src[l.pos+1]
}

func (l *Lexer) peek3() byte {
	if l.pos+2 >= len(l.src) {
		return 0
	}
	return l.src[l.pos+2]
}

func (l *Lexer) advance() byte {
	c := l.src[l.pos]
	l.pos++
	if c == '\n' {
		l.line++
		l.col = 0
	} else {
		l.col++
	}
	return c
}

// Tokenize returns the full token stream, terminated by an EOF token.
func (l *Lexer) Tokenize() []token.Token {
	var toks []token.Token
	for {
		t := l.next()
		toks = append(toks, t)
		l.fps = append(l.fps, l.fingerprint())
		if t.Type == token.EOF {
			return toks
		}
	}
}

// next returns the next token and records its type, so the lexer can recognise a
// trailing-operator line continuation. The lexing itself is in lexToken.
func (l *Lexer) next() token.Token {
	l.pendingBinary = false
	l.pendingSetterAssign = false
	// Whether the token about to be lexed stands in a method-NAME position has to
	// be captured before lexToken moves prevType on, because isContinuationOp is
	// asked about it one token later: a keyword used as a method name
	// (`def in`, `x.then`) is not the keyword operator and does not continue the
	// line, where the same spelling in statement position does.
	fname := l.atMethodName()
	t := l.lexToken()
	l.prevFname = fname
	l.prevType = t.Type
	l.prevBinary = l.pendingBinary
	l.setterAssign = l.pendingSetterAssign
	// Track def-name context across tokens. `def` arms defNamePending; the next
	// IDENT (the method name) consumes it and arms defNameJustRead for exactly the
	// following token, so a `=` hugging that name — and only there — is recognised
	// as the setter terminator (`def x=`). Every other token clears both flags.
	wasPending := l.defNamePending
	l.defNameJustRead = false
	l.defNamePending = false
	switch {
	case t.Type == token.DEF:
		l.defNamePending = true
	case t.Type == token.IDENT && wasPending:
		l.defNameJustRead = true
	}
	return t
}

// regexAmbiguousAfterValueKeyword reports whether the previous token is one of
// the keywords (`super`, `yield`) that may stand as a bare value, so a following
// `/` is ambiguous between a division operator and a regexp-literal argument.
// The caller resolves it with the surrounding-space heuristic.
func (l *Lexer) regexAmbiguousAfterValueKeyword() bool {
	return l.prevType == token.SUPER || l.prevType == token.YIELD
}

// atMethodName reports whether the cursor sits where a method NAME is expected,
// so an operator character there spells that name instead of opening a literal.
// MRI's two lexer states for this are EXPR_FNAME (just after `def`) and EXPR_DOT
// (just after `.`, `&.` or `::`), and neither belongs to EXPR_BEG_ANY — the set
// `parser_yylex` tests before it will call `parse_percent` for a `%` or open a
// regexp for a `/`. So `def %(o)` and `6543.21.%(137)` both name the modulo
// method, and `def /(o)` and `6.0./(2)` both name division, where a value
// position would have read `%(…)` as a %Q string and `/…/` as a regexp.
//
// `alias` and `undef` are in the set for the same reason: MRI's grammar sets
// EXPR_FNAME|EXPR_FITEM for the items of both --
//
//	k_alias fitem {SET_LEX_STATE(EXPR_FNAME|EXPR_FITEM);} fitem
//	k_undef undef_list
//
// -- so an operator character after either spells a method name. Without them
// `alias / +` was refused with "expected a method name", because the `/` opened
// a regexp instead: it is how Pathname aliases its `/`, and CRuby's own
// pathname.rb line 358 is exactly that line.
//
// One predicate rather than a repeated `prevType != token.DEF` at each call site:
// the previous form named only `def`, so all four literal openers silently
// carried the wrong rule after a dot, and `x.%(1)` / `x./(1)` were refused. The
// `alias`/`undef` omission is the same shape a second time, which is the
// argument for the predicate rather than against it.
func (l *Lexer) atMethodName() bool {
	switch l.prevType {
	case token.DEF, token.DOT, token.SAFEDOT, token.SCOPE, token.ALIAS, token.UNDEF:
		return true
	}
	return false
}

// isContinuationOp reports whether a line ending in token type t is incomplete,
// so the trailing newline continues onto the next line rather than terminating
// the statement. These are infix operators (plus comma and a trailing dot) that
// require a right-hand operand. A bare `:` is included: it is only ever the
// ternary separator here (a symbol `:x` and a label `x:` are their own tokens),
// so `expr ? x :`<newline>`y` joins. Deliberately excluded as ambiguous: `|` and
// `&` (block params / block-pass), `^` (pattern pin), `<<` (heredoc opener).
func isContinuationOp(t token.Type) bool {
	switch t {
	case token.PLUS, token.MINUS, token.STAR, token.POW, token.SLASH, token.PERCENT,
		token.EQ, token.EQQ, token.MATCH, token.NMATCH, token.NEQ, token.LT, token.GT, token.LE,
		token.GE, token.SPACESHIP, token.ANDAND, token.OROR,
		token.ASSIGN, token.OPASSIGN, token.COMMA, token.HASHROCKET,
		token.DOT, token.SAFEDOT, token.QUESTION, token.COLON,
		// Trailing low-precedence keyword operators and modifiers whose operand /
		// condition may sit on the next line: `... or\n fail`, `... and\n x`,
		// `do_it unless\n cond`, `foo if\n bar` (MRI joins these lines too).
		token.AND, token.OR, token.IF, token.UNLESS, token.WHILE, token.UNTIL,
		// The clause keywords whose value also may sit on the next line. MRI does
		// not list these anywhere: each sets a value-expecting lexer state, and
		// `parser_yylex`'s '\n' case discards a newline in such a state, so the
		// terminator the grammar wants is simply never emitted. `case_body: k_when
		// case_args then` (parse.y v3_4_0 6191) has no `terms` between `k_when` and
		// `case_args`, so `when`⏎`VALUE then …` can only parse if the newline is
		// swallowed — which is the shape rubygems/request.rb:125 uses. `in` covers
		// both `for x in`⏎`list` and a pattern clause `in`⏎`PATTERN`; `case` covers
		// `case`⏎`subject` (and `k_case terms?` at 6136 already allows the
		// subject-less `case`⏎`when …`).
		token.WHEN, token.IN, token.CASE:
		return true
	}
	return false
}

func (l *Lexer) lexToken() token.Token {
	// Drain any tokens produced ahead of the cursor (a spliced heredoc value).
	if len(l.pending) > 0 {
		t := l.pending[0]
		l.pending = l.pending[1:]
		return t
	}
	startPos, startLine, startCol := l.pos, l.line, l.col
	spaceBefore := l.skipSpaceAndComments()
	line, col := l.line, l.col+1
	mk := func(tt token.Type, lit string) token.Token {
		return token.Token{Type: tt, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
	}

	c := l.peek()
	if c == '/' && !l.forceRegexp {
		if l.slashAmbiguous(spaceBefore) {
			l.snapshot(startPos, startLine, startCol, line, col)
		} else if l.snaps != nil {
			delete(l.snaps, slashKey{line, col}) // a stale entry of an earlier lexing
		}
	}
	switch {
	case c == 0:
		return mk(token.EOF, "")
	case c == '/' && l.forceRegexp:
		l.forceRegexp = false
		return l.lexRegexp(spaceBefore, line, col)
	case c == '/' && l.state == exprBegin && !l.atMethodName() &&
		!(l.regexAmbiguousAfterValueKeyword() && spaceBefore && l.peek2() == ' '):
		// At expression-begin position a '/' opens a regexp literal, not division
		// (the same disambiguation MRI uses via its lexer state). The exception is a
		// method-name position — after `def` or after a `.`/`&.` — where `/` names
		// the division-operator method (`def /(other)`, `6.0./(2)`) rather than
		// opening a pattern.
		//
		// `super`/`yield` may be used as bare values (`super / x`, `yield / 2`),
		// where a `/` spaced on both sides is division, not a regexp argument. The
		// `spaceBefore && spaceAfter` heuristic keeps `super /re/` (arg, no space
		// after) a regexp while making `super / x` division — matching MRI.
		return l.lexRegexp(spaceBefore, line, col)
	case c == '%' && !l.atMethodName() && l.percentBeginsLiteral(spaceBefore) && l.atPercentArray():
		// %w[…] / %i[…] / %W[…] / %I[…] word- and symbol-array literals.
		return l.lexPercentArray(spaceBefore, line, col)
	case c == '%' && !l.atMethodName() && l.percentBeginsLiteral(spaceBefore) && l.atPercentRXS():
		// %r{…}flags regexp, %x{…} backtick command, %s{…} symbol literals.
		return l.lexPercentRXS(spaceBefore, line, col)
	case c == '%' && !l.atMethodName() && l.percentBeginsLiteral(spaceBefore) && l.atPercentString():
		// %q(…) / %Q(…) / %(…) / %W(…) string literals.
		return l.lexPercentString(spaceBefore, line, col)
	case c == '?' && l.charLiteralBegins(spaceBefore) && l.atCharLiteral():
		// A `?x` character literal: a `?` in value position followed by a single
		// character (or backslash escape) that does not run into an identifier. It
		// denotes the one-character String "x" (MRI: `?a == "a"`). The ternary `?`
		// only arises after a value (exprEnd) where it is not a command argument.
		return l.lexCharLiteral(spaceBefore, line, col)
	case c == '\n' || c == ';':
		l.advance()
		l.state = exprBegin
		// A newline that ends a line carrying heredoc(s) skips past their bodies,
		// which were already consumed when the `<<ID` was lexed.
		if c == '\n' && l.htResume > 0 {
			l.pos = l.htResume
			l.line += l.htLines
			l.col = 0
			l.htResume, l.htLines = 0, 0
		}
		// Leading-dot continuation: a newline whose next significant token is `.`
		// or `&.` does not terminate the statement — the dot line chains onto the
		// previous expression (MRI joins such lines in the lexer). `;` is an
		// explicit terminator and is never suppressed this way.
		if c == '\n' && l.nextLineStartsWithDot() {
			return l.next()
		}
		// Inside an `alias`/`undef` fitem list, a trailing operator names a method
		// (`alias eql? ==`) and must not continue the line; the newline closes it.
		if l.inFitemList {
			l.inFitemList = false
			return mk(token.NEWLINE, "\\n")
		}
		// Trailing-operator continuation: a line ending in an infix operator
		// (`a ||`, `x +`, a trailing comma, …) is incomplete and joins the next
		// line. `;` is an explicit terminator and is never suppressed this way.
		if c == '\n' && isContinuationOp(l.prevType) && !l.setterAssign && !l.prevFname {
			return l.next()
		}
		// The ambiguous bitwise/shift operators `|`/`&`/`^`/`<<` continue a line
		// only when they were lexed in binary position (`new_args <<`⏎`x`,
		// `… secure_compare(…) &`⏎`…`); in operand position they open a block param
		// list, a block-pass, a heredoc, or a pattern pin and must not join.
		if c == '\n' && l.prevBinary {
			switch l.prevType {
			case token.PIPE, token.AMPER, token.CARET, token.SHOVEL:
				return l.next()
			}
		}
		return mk(token.NEWLINE, "\\n")
	case isDigit(c):
		return l.lexNumber(spaceBefore, line, col)
	case isIdentStart(c):
		return l.lexIdent(spaceBefore, line, col)
	case c == '"':
		return l.lexString(spaceBefore, line, col)
	case c == '\'':
		return l.lexSingleQuote(spaceBefore, line, col)
	case c == '`' && l.prevType == token.DEF:
		// `def \`(cmd); end` — the backtick names the backtick method, not a
		// command literal. Emit a SYMBOL-like XSTRING sentinel the parser maps to "`".
		l.advance()
		l.state = exprBegin
		return mk(token.XSTRING, "`")
	case c == '`':
		return l.lexBacktick(spaceBefore, line, col)
	case c == '@':
		return l.lexIvar(spaceBefore, line, col)
	case c == '$':
		return l.lexGvar(spaceBefore, line, col)
	case c == ':' && (isIdentStart(l.peek2()) || l.peek2() == '@' || l.peek2() == '$'):
		return l.lexSymbol(spaceBefore, line, col)
	case c == ':' && symbolOpAt(l.src, l.pos+1) != "":
		// Operator-method symbol: :+, :<<, :[]=, …
		return l.lexSymbol(spaceBefore, line, col)
	case c == ':' && l.peek2() == '"':
		// Quoted symbol, possibly interpolated: :"foo bar", :"a#{x}".
		return l.lexSymbol(spaceBefore, line, col)
	case c == ':' && l.peek2() == '\'':
		// Single-quoted symbol: :'foo.bar', :'data-remote' (no interpolation).
		return l.lexSymbol(spaceBefore, line, col)
	}

	// Operators and delimiters.
	// Record whether we are at expression-end (after a value) before consuming the
	// operator. This disambiguates the ambiguous trailing operators `|`/`&`/`^`/`<<`
	// at end-of-line: in binary position (after a value) a trailing one continues
	// the line; in operand position it is a block param / block-pass / heredoc /
	// pattern pin and does not.
	binaryPos := l.state == exprEnd
	l.advance()
	switch c {
	case '+':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "+")
		}
		l.state = exprBegin
		return mk(token.PLUS, "+")
	case '-':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "-")
		}
		if l.peek() == '>' { // -> stabby lambda
			l.advance()
			l.state = exprBegin
			return mk(token.ARROW, "->")
		}
		l.state = exprBegin
		return mk(token.MINUS, "-")
	case '*':
		if l.peek() == '*' {
			l.advance()
			if l.peek() == '=' { // `**=` power-assignment
				l.advance()
				l.state = exprBegin
				return mk(token.OPASSIGN, "**")
			}
			l.state = exprBegin
			return mk(token.POW, "**")
		}
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "*")
		}
		l.state = exprBegin
		return mk(token.STAR, "*")
	case '/':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "/")
		}
		l.state = exprBegin
		return mk(token.SLASH, "/")
	case '%':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "%")
		}
		l.state = exprBegin
		return mk(token.PERCENT, "%")
	case '(':
		l.state = exprBegin
		return mk(token.LPAREN, "(")
	case ')':
		l.state = exprEnd
		return mk(token.RPAREN, ")")
	case '{':
		l.state = exprBegin
		if n := len(l.interpBraces); n > 0 {
			l.interpBraces[n-1]++
		}
		return mk(token.LBRACE, "{")
	case '}':
		if n := len(l.interpBraces); n > 0 {
			if l.interpBraces[n-1] == 0 {
				l.interpBraces = l.interpBraces[:n-1] // this '}' closes the interpolation
				return l.continueString(line, col)
			}
			l.interpBraces[n-1]--
		}
		l.state = exprEnd
		return mk(token.RBRACE, "}")
	case '[':
		l.state = exprBegin
		return mk(token.LBRACKET, "[")
	case ']':
		l.state = exprEnd
		return mk(token.RBRACKET, "]")
	case '|':
		if l.peek() == '|' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				l.state = exprBegin
				return mk(token.OPASSIGN, "||")
			}
			l.state = exprBegin
			return mk(token.OROR, "||")
		}
		if l.peek() == '=' { // |= bitwise-or assignment
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "|")
		}
		l.state = exprBegin
		l.pendingBinary = binaryPos
		return mk(token.PIPE, "|")
	case '&':
		if l.peek() == '&' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				l.state = exprBegin
				return mk(token.OPASSIGN, "&&")
			}
			l.state = exprBegin
			return mk(token.ANDAND, "&&")
		}
		if l.peek() == '.' { // &. safe navigation
			l.advance()
			l.state = exprBegin
			return mk(token.SAFEDOT, "&.")
		}
		if l.peek() == '=' { // &= bitwise-and assignment
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "&")
		}
		l.state = exprBegin
		l.pendingBinary = binaryPos
		return mk(token.AMPER, "&")
	case ',':
		l.state = exprBegin
		return mk(token.COMMA, ",")
	case '.':
		if l.peek() == '.' {
			l.advance()
			if l.peek() == '.' {
				l.advance()
				l.state = exprBegin
				return mk(token.DOTDOTDOT, "...")
			}
			l.state = exprBegin
			return mk(token.DOTDOT, "..")
		}
		l.state = exprBegin
		return mk(token.DOT, ".")
	case '=':
		if l.peek() == '=' {
			l.advance()
			if l.peek() == '=' {
				l.advance()
				l.state = exprBegin
				return mk(token.EQQ, "===")
			}
			l.state = exprBegin
			return mk(token.EQ, "==")
		}
		if l.peek() == '>' {
			l.advance()
			l.state = exprBegin
			return mk(token.HASHROCKET, "=>")
		}
		if l.peek() == '~' { // =~ match operator
			l.advance()
			l.state = exprBegin
			return mk(token.MATCH, "=~")
		}
		l.state = exprBegin
		// A `=` hugging the def method name is the setter terminator (`def x=`); flag
		// it so its trailing newline is not suppressed as a line continuation.
		if l.defNameJustRead {
			l.pendingSetterAssign = true
		}
		return mk(token.ASSIGN, "=")
	case '!':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.NEQ, "!=")
		}
		if l.peek() == '~' { // !~ does-not-match operator
			l.advance()
			l.state = exprBegin
			return mk(token.NMATCH, "!~")
		}
		l.state = exprBegin
		return mk(token.BANG, "!")
	case '<':
		if l.peek() == '=' {
			l.advance()
			if l.peek() == '>' { // <=>
				l.advance()
				l.state = exprBegin
				return mk(token.SPACESHIP, "<=>")
			}
			l.state = exprBegin
			return mk(token.LE, "<=")
		}
		if l.peek() == '<' { // <<, <<= or a heredoc
			l.advance()
			if l.peek() == '=' {
				l.advance()
				l.state = exprBegin
				return mk(token.OPASSIGN, "<<")
			}
			if l.atHeredoc(spaceBefore) {
				return l.lexHeredoc(spaceBefore, line, col)
			}
			l.state = exprBegin
			l.pendingBinary = binaryPos
			return mk(token.SHOVEL, "<<")
		}
		l.state = exprBegin
		return mk(token.LT, "<")
	case '>':
		if l.peek() == '=' {
			l.advance()
			l.state = exprBegin
			return mk(token.GE, ">=")
		}
		if l.peek() == '>' { // >> (right shift), or >>= shift-assignment
			l.advance()
			if l.peek() == '=' {
				l.advance()
				l.state = exprBegin
				return mk(token.OPASSIGN, ">>")
			}
			l.state = exprBegin
			return mk(token.RSHIFT, ">>")
		}
		l.state = exprBegin
		return mk(token.GT, ">")
	case '?':
		l.state = exprBegin
		return mk(token.QUESTION, "?")
	case ':':
		if l.peek() == ':' { // :: constant scope resolution
			l.advance()
			l.state = exprBegin
			return mk(token.SCOPE, "::")
		}
		l.state = exprBegin
		return mk(token.COLON, ":")
	case '^':
		if l.peek() == '=' { // ^= bitwise-xor assignment
			l.advance()
			l.state = exprBegin
			return mk(token.OPASSIGN, "^")
		}
		l.state = exprBegin
		l.pendingBinary = binaryPos
		return mk(token.CARET, "^")
	case '~':
		l.state = exprBegin
		return mk(token.TILDE, "~")
	}
	return mk(token.ILLEGAL, string(c))
}

// skipSpaceAndComments consumes spaces, tabs, comments and line continuations,
// returning whether any whitespace was seen (feeds SpaceBefore). Newlines are
// significant and are NOT skipped here.
func (l *Lexer) skipSpaceAndComments() bool {
	seen := false
	for {
		c := l.peek()
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			l.advance()
			seen = true
		case c == '\\' && l.peek2() == '\n': // line continuation
			l.advance()
			l.advance()
			seen = true
		case c == '#': // comment to end of line
			for l.peek() != '\n' && l.peek() != 0 {
				l.advance()
			}
			seen = true
		case c == '=' && l.atBlockComment():
			// `=begin` … `=end` block comment: from a line that begins with `=begin`
			// (at column 0) through the line that begins with `=end`, inclusive.
			l.skipBlockComment()
			seen = true
		default:
			return seen
		}
	}
}

// atBlockComment reports whether the cursor (on a `=`) opens an `=begin` block
// comment: the `=` must be at the start of a line and be followed by `begin` and
// then a whitespace character or end of line/input.
func (l *Lexer) atBlockComment() bool {
	if l.pos != 0 && l.src[l.pos-1] != '\n' {
		return false
	}
	const kw = "=begin"
	if l.pos+len(kw) > len(l.src) || string(l.src[l.pos:l.pos+len(kw)]) != kw {
		return false
	}
	if l.pos+len(kw) == len(l.src) {
		return true
	}
	switch l.src[l.pos+len(kw)] {
	case ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

// skipBlockComment consumes an `=begin` … `=end` block comment, leaving the
// cursor at the newline that ends the `=end` line (or at EOF). The terminator is
// a line that begins with `=end` at column 0.
func (l *Lexer) skipBlockComment() {
	for {
		// Consume to (but not past) the end of the current line.
		for l.peek() != '\n' && l.peek() != 0 {
			l.advance()
		}
		if l.peek() == 0 {
			return // unterminated; treat the rest of the input as the comment
		}
		l.advance() // the newline
		// A line beginning with `=end` (optionally followed by trailing text) closes
		// the comment.
		const end = "=end"
		if l.pos+len(end) <= len(l.src) && string(l.src[l.pos:l.pos+len(end)]) == end {
			isEnd := l.pos+len(end) == len(l.src)
			if !isEnd {
				switch l.src[l.pos+len(end)] {
				case ' ', '\t', '\r', '\n':
					isEnd = true
				}
			}
			if isEnd {
				for l.peek() != '\n' && l.peek() != 0 {
					l.advance()
				}
				return
			}
		}
	}
}

// nextLineStartsWithDot reports whether the first significant character at or
// after the cursor — skipping spaces, tabs, CR, blank lines, and comments — is a
// leading `.` (method-chain dot, not a `..`/`...` range) or `&.` safe-nav dot.
// It does not advance the cursor.
func (l *Lexer) nextLineStartsWithDot() bool {
	p := l.pos
	for p < len(l.src) {
		switch c := l.src[p]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v':
			p++
		case c == '#': // comment to end of line
			for p < len(l.src) && l.src[p] != '\n' {
				p++
			}
		case c == '.':
			// A `.` chains; a `..`/`...` range does not.
			return p+1 >= len(l.src) || l.src[p+1] != '.'
		case c == '&':
			return p+1 < len(l.src) && l.src[p+1] == '.'
		default:
			return false
		}
	}
	return false
}

func (l *Lexer) lexNumber(spaceBefore bool, line, col int) token.Token {
	// Radix-prefixed integer literals: 0x/0X (hex), 0o/0O (octal), 0b/0B
	// (binary), 0d/0D (explicit decimal). A bare leading zero (0NN) is octal and
	// is handled by base-0 decoding in the parser, so it needs no special lexing.
	if l.peek() == '0' {
		switch l.peek2() {
		case 'x', 'X', 'o', 'O', 'b', 'B', 'd', 'D':
			return l.lexRadixInt(spaceBefore, line, col)
		}
	}
	start := l.pos
	for isDigit(l.peek()) || l.peek() == '_' {
		l.advance()
	}
	isFloat := false
	if l.peek() == '.' && isDigit(l.peek2()) {
		isFloat = true
		l.advance() // '.'
		for isDigit(l.peek()) || l.peek() == '_' {
			l.advance()
		}
	}
	// Exponent: e/E with an optional sign and digits. An exponent always makes
	// the literal a Float, even without a fractional part (Ruby: 1e3 == 1000.0).
	if c := l.peek(); c == 'e' || c == 'E' {
		n := l.peek2()
		expDigits := isDigit(n) || ((n == '+' || n == '-') && l.pos+2 < len(l.src) && isDigit(l.src[l.pos+2]))
		if expDigits {
			isFloat = true
			l.advance() // e/E
			if l.peek() == '+' || l.peek() == '-' {
				l.advance()
			}
			for isDigit(l.peek()) || l.peek() == '_' {
				l.advance()
			}
		}
	}
	lit := stripUnderscores(string(l.src[start:l.pos]))
	suffix := l.numberLiteralSuffix()
	l.state = exprEnd
	tt := token.INT
	if isFloat {
		tt = token.FLOAT
	}
	return token.Token{Type: tt, Lit: lit, Flags: suffix, Line: line, Col: col, SpaceBefore: spaceBefore}
}

// numberLiteralSuffix consumes a trailing `r` (rational) and/or `i` (imaginary)
// suffix at the cursor and returns it ("", "r", "i" or "ri"), mirroring MRI's
// number_literal_suffix (parse.y v3_4_0 9044-9071). Two details of that function
// are load-bearing and are the reason this is one helper rather than an inline
// test at each numeric path:
//
//   - an `r` after an `i` is masked off ("rational of complex is disallowed"), so
//     `2ri` carries both suffixes while `2ir` carries neither;
//   - if the character that ends the scan is a letter, `_`, or non-ASCII, the
//     WHOLE suffix is rejected and the cursor rewinds (`p->lex.pcur = lastp`).
//     That is why `2rescue nil` is `2` followed by the modifier `rescue` and not
//     the rational `2r` followed by `escue`, and why `2x` is `2` then `x`.
//
// Every numeric path (decimal, and each radix prefix — parse.y calls it at 9839,
// 9863, 9892 and 9920) uses NUM_SUFFIX_ALL, so no caller needs a mask argument.
func (l *Lexer) numberLiteralSuffix() string {
	startPos, startCol := l.pos, l.col
	suffix := ""
	mayI, mayR := true, true
	for {
		switch c := l.peek(); {
		case c == 'i' && mayI:
			mayI, mayR = false, false // `2ri` is legal; `2ir` is not
			suffix += "i"
			l.advance()
			continue
		case c == 'r' && mayR:
			mayR = false
			suffix += "r"
			l.advance()
			continue
		case isIdentStart(c): // letters, `_`, and every non-ASCII byte
			// The suffix scan ran into a letter or `_`: reject the whole suffix and
			// rewind, so the digits stand alone and the letters lex as their own
			// token. No suffix character is ever a newline, so the column rewinds by
			// the same amount as the position.
			l.pos, l.col = startPos, startCol
			return ""
		}
		return suffix
	}
}

// lexRadixInt lexes a prefixed integer literal (cursor on the leading '0'). The
// emitted Lit keeps a Go-recognisable lowercase prefix (0x/0o/0b) so the parser
// can decode it with base 0; an explicit-decimal 0d literal drops its prefix.
// Underscores between digits are allowed. With no digits after the prefix it
// returns ILLEGAL.
func (l *Lexer) lexRadixInt(spaceBefore bool, line, col int) token.Token {
	l.advance()                // '0'
	kind := l.advance() | 0x20 // letter, lower-cased
	ok := radixDigit(kind)
	var digits []byte
	for {
		c := l.peek()
		if c == '_' {
			l.advance()
			continue
		}
		if !ok(c) {
			break
		}
		digits = append(digits, l.advance())
	}
	if len(digits) == 0 {
		l.state = exprEnd
		return token.Token{Type: token.ILLEGAL, Lit: "invalid numeric literal", Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// A radix-prefixed integer takes the same `r`/`i` suffixes as a decimal one:
	// parse.y v3_4_0 calls number_literal_suffix(NUM_SUFFIX_ALL) on the hex (9839),
	// binary (9863), explicit-decimal (9892) and octal (9920) paths exactly as it
	// does on the decimal one, so `0x10r` is (16/1) and `0b10i` is (0+2i). The
	// suffix letters cannot be mistaken for digits: `r` and `i` are outside every
	// radix's digit set, so the digit scan above always stops before them.
	suffix := l.numberLiteralSuffix()
	l.state = exprEnd
	lit := string(digits)
	if kind != 'd' {
		lit = "0" + string(kind) + lit
	}
	return token.Token{Type: token.INT, Lit: lit, Flags: suffix, Line: line, Col: col, SpaceBefore: spaceBefore}
}

// radixDigit returns the digit-membership test for a radix prefix letter.
func radixDigit(kind byte) func(byte) bool {
	switch kind {
	case 'x':
		return func(c byte) bool {
			return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		}
	case 'o':
		return func(c byte) bool { return c >= '0' && c <= '7' }
	case 'b':
		return func(c byte) bool { return c == '0' || c == '1' }
	default: // 'd'
		return isDigit
	}
}

func (l *Lexer) lexIdent(spaceBefore bool, line, col int) token.Token {
	start := l.pos
	for isIdentPart(l.peek()) {
		l.advance()
	}
	// A plain identifier immediately followed by a single ':' is a hash label
	// (`name:`), as in Ruby. The ':' is consumed; Lit holds the name.
	if l.peek() == ':' && l.peek2() != ':' {
		lit := string(l.src[start:l.pos])
		l.advance() // ':'
		l.state = exprBegin
		return token.Token{Type: token.LABEL, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// Trailing ? or ! is part of a method name (e.g. empty?, save!).
	if c := l.peek(); c == '?' || c == '!' {
		l.advance()
		// A predicate/bang method name immediately followed by a single ':' is a
		// hash label too (`frozen?: …`, `has_key?: …`, `valid!: …`).
		if l.peek() == ':' && l.peek2() != ':' {
			lit := string(l.src[start:l.pos])
			l.advance() // ':'
			l.state = exprBegin
			return token.Token{Type: token.LABEL, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
		}
	}
	lit := string(l.src[start:l.pos])
	tt := token.LookupIdent(lit)
	// After a value-like keyword/identifier, the next state is "end"; after a
	// keyword that introduces an expression it stays "begin".
	switch tt {
	case token.IDENT, token.CONST, token.NIL, token.TRUE, token.FALSE, token.SELF, token.END:
		l.state = exprEnd
	default:
		l.state = exprBegin
	}
	if tt == token.ALIAS || tt == token.UNDEF {
		l.inFitemList = true
	}
	return token.Token{Type: tt, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
}

// lexSymbol lexes :name (the leading ':' is at the cursor and the next byte is
// known to start an identifier). Lit holds the name without the colon.
// symbolOps are the operator method names that can appear as a symbol (`:+`,
// `:[]=`, …), ordered so the first prefix match is the longest.
var symbolOps = []string{
	"[]=", "<=>", "===", "[]", "==", "=~", "!~", "!=", "<<", ">>", "<=", ">=", "**",
	"+@", "-@", "+", "-", "*", "/", "%", "<", ">", "&", "|", "^", "~", "!", "`",
}

// symbolOpAt returns the operator-symbol name starting at src[i], or "".
func symbolOpAt(src []byte, i int) string {
	if i >= len(src) {
		return ""
	}
	rest := src[i:]
	for _, op := range symbolOps {
		if len(rest) >= len(op) && string(rest[:len(op)]) == op {
			return op
		}
	}
	return ""
}

func (l *Lexer) lexSymbol(spaceBefore bool, line, col int) token.Token {
	l.advance() // ':'
	// Quoted symbols: :"foo bar" (and the interpolated :"a#{x}" form).
	if l.peek() == '"' {
		return l.lexQuotedSymbol(spaceBefore, line, col)
	}
	// Single-quoted symbols: :'foo.bar', :'data-remote' — no interpolation, the
	// body's only escapes are \' and \\, exactly as a single-quoted string.
	if l.peek() == '\'' {
		str := l.lexSingleQuote(spaceBefore, line, col)
		if str.Type == token.ILLEGAL {
			return str
		}
		return token.Token{Type: token.SYMBOL, Lit: str.Lit, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// Operator-method symbols: :+, :<=>, :[]=, …
	if op := symbolOpAt(l.src, l.pos); op != "" {
		for range op {
			l.advance()
		}
		l.state = exprEnd
		return token.Token{Type: token.SYMBOL, Lit: op, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	start := l.pos
	// Variable-name symbols: :@ivar, :@@cvar, :$global — including the special
	// globals (:$~ :$! :$& :$` …), the option globals (:$-w), and match-group
	// references (:$1), which are complete as soon as their one special byte /
	// digit run is consumed and take no ?/!/= suffix.
	switch l.peek() {
	case '@':
		l.advance()
		if l.peek() == '@' {
			l.advance()
		}
	case '$':
		l.advance()
		switch c := l.peek(); {
		case c == '-':
			l.advance()
			if isIdentPart(l.peek()) {
				l.advance()
			}
			l.state = exprEnd
			return token.Token{Type: token.SYMBOL, Lit: string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
		case isSpecialGvar(c):
			l.advance()
			l.state = exprEnd
			return token.Token{Type: token.SYMBOL, Lit: string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
		case c >= '1' && c <= '9':
			for l.peek() >= '0' && l.peek() <= '9' {
				l.advance()
			}
			l.state = exprEnd
			return token.Token{Type: token.SYMBOL, Lit: string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
		}
	}
	for isIdentPart(l.peek()) {
		l.advance()
	}
	switch c := l.peek(); {
	case c == '?' || c == '!': // :empty?, :save!
		l.advance()
	case c == '=' && l.peek2() != '~' && l.peek2() != '>' &&
		(l.peek2() != '=' || l.peek3() == '>'):
		// Setter symbol `:name=`, but not `:foo=~` / `:foo=>` / `:foo==`. MRI's
		// parse_ident (parse.y v3_4_0) takes the `=` into the name when, in
		// EXPR_FNAME, the byte after it is neither `~` nor `>` and is either not
		// `=` or is an `=` followed by `>`:
		//   `(!peek(p,'~') && !peek(p,'>') && (!peek(p,'=') || peek_n(p,'>',1)))`
		// That last clause is what makes `{:a==>1}` the pair `:a= => 1`, while
		// `{:a ==> 1}` (where the `:a` has already ended) is a syntax error.
		l.advance()
	}
	l.state = exprEnd
	return token.Token{Type: token.SYMBOL, Lit: string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
}

// lexQuotedSymbol lexes a :"…" symbol (cursor on the opening quote). With no
// interpolation it is a single SYMBOL whose value is the escape-processed body;
// an interpolated body becomes a spliced `"…".to_sym`.
func (l *Lexer) lexQuotedSymbol(spaceBefore bool, line, col int) token.Token {
	content, ok := l.scanQuotedRaw()
	l.state = exprEnd
	if !ok {
		return token.Token{Type: token.ILLEGAL, Lit: "unterminated symbol", Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// Re-lex the body as a double-quoted string (the raw bytes already form a
	// valid one, since the closing quote was found respecting escapes and #{}).
	var body []token.Token
	for _, t := range New(`"` + content + `"`).Tokenize() {
		if t.Type != token.EOF {
			body = append(body, t)
		}
	}
	if len(body) == 1 && body[0].Type == token.STRING {
		return token.Token{Type: token.SYMBOL, Lit: body[0].Lit, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	body[0].Line, body[0].Col, body[0].SpaceBefore = line, col, spaceBefore
	rest := append(body[1:],
		token.Token{Type: token.DOT, Lit: "."},
		token.Token{Type: token.IDENT, Lit: "to_sym"})
	l.pending = append(l.pending, rest...)
	return body[0]
}

// scanQuotedRaw reads a double-quoted body (cursor on the opening quote) and
// returns its raw bytes (escapes and #{…} left intact), consuming the closing
// quote. ok is false if the input ends first. A quote inside an escape or an
// interpolation does not close the literal.
func (l *Lexer) scanQuotedRaw() (string, bool) {
	l.advance() // opening quote
	var buf []byte
	depth := 0
	for {
		c := l.peek()
		switch {
		case c == 0:
			return string(buf), false
		case depth == 0 && c == '"':
			l.advance()
			return string(buf), true
		case c == '\\':
			buf = append(buf, l.advance())
			if l.peek() != 0 {
				buf = append(buf, l.advance())
			}
		case c == '#' && l.peek2() == '{':
			depth++
			buf = append(buf, l.advance(), l.advance())
		default:
			if depth > 0 {
				switch c {
				case '{':
					depth++
				case '}':
					depth--
				}
			}
			buf = append(buf, l.advance())
		}
	}
}

// lexGvar lexes a global variable: $name, the match-data specials $~ $& $` $',
// or $1.. (last-match group references).
func (l *Lexer) lexGvar(spaceBefore bool, line, col int) token.Token {
	l.advance() // '$'
	start := l.pos
	switch c := l.peek(); {
	case c == '-':
		// Option globals: `$-I`, `$-d`, `$-w`, `$-0`, … — a `-` plus one name char.
		l.advance() // '-'
		if isIdentPart(l.peek()) {
			l.advance()
		}
	case isSpecialGvar(c):
		// Single-character special globals: $~ $& $` $' $! $@ $/ $\ $; $, $.
		// $< $> $? $* $$ $: $" $= $+ (and the like). Each is exactly one byte.
		// This is MRI's parse_gvar switch (parse.y v3_4_0), whose tGVAR arm lists
		// `_ ~ * $ ? ! @ / \ ; , . = : < > "` and whose tBACK_REF arm adds
		// `& ` ' +`; `$=` (the obsolete ignore-case flag) belongs to it and was
		// the one missing here, which made `p $=` a lexer error.
		l.advance()
	case c >= '1' && c <= '9':
		for l.peek() >= '0' && l.peek() <= '9' {
			l.advance()
		}
	default:
		for isIdentPart(l.peek()) {
			l.advance()
		}
		if start == l.pos { // a bare '$' with no name is illegal
			return token.Token{Type: token.ILLEGAL, Lit: "$", Line: line, Col: col, SpaceBefore: spaceBefore}
		}
	}
	l.state = exprEnd
	return token.Token{Type: token.GVAR, Lit: "$" + string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
}

func (l *Lexer) lexIvar(spaceBefore bool, line, col int) token.Token {
	l.advance() // '@'
	// A second '@' makes this a class variable (@@name).
	kind, prefix := token.IVAR, "@"
	if l.peek() == '@' {
		l.advance()
		kind, prefix = token.CVAR, "@@"
	}
	start := l.pos
	for isIdentPart(l.peek()) {
		l.advance()
	}
	if start == l.pos { // a bare '@' / '@@' with no name is illegal
		return token.Token{Type: token.ILLEGAL, Lit: prefix, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	l.state = exprEnd
	return token.Token{Type: kind, Lit: prefix + string(l.src[start:l.pos]), Line: line, Col: col, SpaceBefore: spaceBefore}
}

// lexRegexp lexes a /pattern/flags regexp literal. The opening '/' is at the
// cursor. Escapes are preserved verbatim into the source (so \d, \. and the
// like reach the engine untouched) except that an escaped delimiter \/ becomes
// a literal '/'. Trailing flag letters i, m, x and o (the "interpolate once"
// flag) plus the encoding flags n (ASCII-8BIT), u (UTF-8), e (EUC-JP) and s
// (Windows-31J) are collected into Flags in source order; any other trailing
// lowercase letters are consumed but not recorded (ignored gracefully).
func (l *Lexer) lexRegexp(spaceBefore bool, line, col int) token.Token {
	l.advance() // opening '/'
	var src []byte
	for {
		c := l.peek()
		if c == 0 {
			l.unterminated = true
			break // unterminated; emit what we have (parser will still build a literal)
		}
		if c == '/' {
			l.advance() // closing '/'
			break
		}
		if c == '#' && l.peek2() == '{' {
			// An interpolation `#{…}` is copied verbatim into the source; a `/` (or a
			// nested regexp `/…/`) inside it must not be mistaken for the closing
			// delimiter, so consume the whole brace-balanced interpolation as-is.
			src = append(src, l.advance(), l.advance()) // '#' '{'
			src = l.copyInterpolation(src)
			continue
		}
		if c == '\\' {
			l.advance()
			esc := l.peek()
			if esc == 0 {
				src = append(src, '\\')
				break
			}
			l.advance()
			if esc == '/' {
				src = append(src, '/') // \/ → literal slash
			} else {
				src = append(src, '\\', esc) // keep the escape for the engine
			}
			continue
		}
		src = append(src, l.advance())
	}
	var flags []byte
	for {
		c := l.peek()
		if c < 'a' || c > 'z' {
			break
		}
		l.advance()
		if c == 'i' || c == 'm' || c == 'x' || c == 'o' ||
			c == 'n' || c == 'u' || c == 'e' || c == 's' {
			flags = append(flags, c)
		}
	}
	l.state = exprEnd
	return token.Token{Type: token.REGEXP, Lit: string(src), Flags: string(flags), Line: line, Col: col, SpaceBefore: spaceBefore}
}

// copyInterpolation copies a brace-balanced `#{…}` interpolation body verbatim
// onto dst, having already consumed the opening `#{`. It stops after the
// matching `}`. Strings (`"…"`, `'…'`) inside the body are copied whole so a `}`
// or `/` in them does not affect balancing; an unterminated body stops at EOF.
// Used by regexp lexing so a nested regexp `/…/` inside `#{…}` is not mistaken
// for the regexp's closing delimiter.
func (l *Lexer) copyInterpolation(dst []byte) []byte {
	depth := 1
	for {
		c := l.peek()
		if c == 0 {
			return dst
		}
		switch c {
		case '{':
			depth++
			dst = append(dst, l.advance())
		case '}':
			depth--
			dst = append(dst, l.advance())
			if depth == 0 {
				return dst
			}
		case '"', '\'':
			dst = l.copyQuoted(dst, c)
		case '\\':
			dst = append(dst, l.advance())
			if l.peek() != 0 {
				dst = append(dst, l.advance())
			}
		default:
			dst = append(dst, l.advance())
		}
	}
}

// copyQuoted copies a quoted string starting at the opening quote `q` (`"` or
// `'`) verbatim onto dst, including the closing quote, honouring backslash
// escapes. It is used inside copyInterpolation so braces inside a string do not
// affect interpolation brace-balancing.
func (l *Lexer) copyQuoted(dst []byte, q byte) []byte {
	dst = append(dst, l.advance()) // opening quote
	for {
		c := l.peek()
		if c == 0 {
			return dst
		}
		if c == '\\' {
			dst = append(dst, l.advance())
			if l.peek() != 0 {
				dst = append(dst, l.advance())
			}
			continue
		}
		dst = append(dst, l.advance())
		if c == q {
			return dst
		}
	}
}

// charLiteralBegins reports whether a `?` may open a character literal here,
// mirroring the regexp/percent rule: at expression-begin a value is expected, and
// in command-argument position (just after a value, but with a space before the
// `?` and the payload hugging it) the `?x` is the argument — `p ?a` is `p("a")`
// while `x ? y : z` (spaces around `?`) stays ternary.
func (l *Lexer) charLiteralBegins(spaceBefore bool) bool {
	if l.state == exprBegin {
		return true
	}
	// Command-argument position: just after a bareword that may be a method name
	// (an IDENT/CONST), with a space before the `?` and the payload hugging it.
	// This mirrors MRI's EXPR_CMDARG: `p ?a` is `p("a")`, while after a literal /
	// `)` / `]` (a finished value) `?` is ternary even with surrounding spaces.
	return spaceBefore && (l.prevType == token.IDENT || l.prevType == token.CONST)
}

// atCharLiteral reports whether a `?` at the cursor (known to be in value
// position) opens a `?x` character literal rather than the ternary operator. A
// char literal needs a single character payload: either a `\`-escape (`?\n`,
// `?\s`, `?\101`), or one character (possibly a multi-byte UTF-8 rune) that is
// not whitespace and is not the start of a longer word — i.e. an alphanumeric
// payload must not be followed by another identifier byte (`?ab` is not a char
// literal; `?a.upcase` is `?a` then `.upcase`).
func (l *Lexer) atCharLiteral() bool {
	n := l.peek2()
	if n == 0 || n == ' ' || n == '\t' || n == '\n' || n == '\r' || n == '\f' || n == '\v' {
		return false
	}
	if n == '\\' { // an escape always forms a char literal (?\n, ?\s, ?\\)
		return true
	}
	// A multi-byte UTF-8 lead byte (>= 0x80) starts a single-rune payload (`?é`):
	// it is taken whole, so the bytes that follow it are its own continuation
	// bytes, not a longer word. (Checked before the identifier rule below, which
	// would otherwise treat the rune's continuation bytes as more ident chars.)
	if n >= 0x80 {
		return true
	}
	// A plain ASCII byte that begins an identifier must stand alone: the byte
	// after it must not continue an identifier word (so `?a` is a char but `?ab`
	// is not). A non-identifier payload (`?|`, `?/`, `?.`) is always a char.
	if isIdentPart(n) {
		third := byte(0)
		if l.pos+2 < len(l.src) {
			third = l.src[l.pos+2]
		}
		return !isIdentPart(third)
	}
	return true
}

// lexCharLiteral lexes a `?x` character literal (cursor on the `?`), producing a
// STRING token holding the single character. It resolves the same backslash
// escapes a double-quoted string does; a multi-byte UTF-8 rune is taken whole.
func (l *Lexer) lexCharLiteral(spaceBefore bool, line, col int) token.Token {
	l.advance() // '?'
	var val string
	if l.peek() == '\\' {
		l.advance() // backslash
		esc := l.advance()
		switch esc {
		case 'n':
			val = "\n"
		case 't':
			val = "\t"
		case 'r':
			val = "\r"
		case 's':
			val = " "
		case 'a':
			val = "\x07"
		case 'b':
			val = "\x08"
		case 'v':
			val = "\x0b"
		case 'f':
			val = "\x0c"
		case 'e':
			val = "\x1b"
		case 'x':
			// `?\xHH` — a hex byte (one or two hex digits). Consume the digits so
			// they are not lexed as a trailing integer.
			val = "\x00"
			l.consumeHexEscape(2)
		case 'u':
			// `?\uHHHH` or `?\u{H…}` — a Unicode escape. Consume the payload.
			val = "u"
			l.consumeUnicodeEscape()
		case 'C', 'M':
			// Control/meta escapes: `?\C-a`, `?\M-x`, and combined `?\M-\C-a`.
			// Consume the `-` and the (possibly itself-escaped) target character.
			val = string(esc)
			l.consumeControlMetaEscape()
		case '0', '1', '2', '3', '4', '5', '6', '7':
			// Octal escape `?\0`, `?\012` — consume up to two further octal digits.
			val = "\x00"
			for i := 0; i < 2; i++ {
				if c := l.peek(); c >= '0' && c <= '7' {
					l.advance()
				} else {
					break
				}
			}
		default:
			val = string(esc)
		}
	} else {
		// One character: a full UTF-8 rune (its continuation bytes are >= 0x80).
		var b []byte
		b = append(b, l.advance())
		for l.peek() >= 0x80 {
			b = append(b, l.advance())
		}
		val = string(b)
	}
	l.state = exprEnd
	return token.Token{Type: token.STRING, Lit: val, Line: line, Col: col, SpaceBefore: spaceBefore}
}

// consumeHexEscape consumes up to max hexadecimal digits at the cursor, used to
// swallow the digits of a `\xHH` escape so they are not re-lexed as an integer.
func (l *Lexer) consumeHexEscape(max int) {
	for i := 0; i < max; i++ {
		if isHexDigit(l.peek()) {
			l.advance()
		} else {
			break
		}
	}
}

// consumeUnicodeEscape consumes a `\u` payload at the cursor: either `{H… H…}`
// (one or more space-separated code points) or exactly four hex digits.
func (l *Lexer) consumeUnicodeEscape() {
	if l.peek() == '{' {
		l.advance()
		for l.peek() != '}' && l.peek() != 0 {
			l.advance()
		}
		if l.peek() == '}' {
			l.advance()
		}
		return
	}
	l.consumeHexEscape(4)
}

// consumeControlMetaEscape consumes the remainder of a `\C-x` / `\M-x` control or
// meta escape at the cursor (the leading `\C`/`\M` is already consumed): an
// optional `-`, then the target — itself possibly a `\`-escape (`\M-\C-a`).
func (l *Lexer) consumeControlMetaEscape() {
	if l.peek() == '-' {
		l.advance()
	}
	if l.peek() == '\\' {
		l.advance()
		// A nested control/meta escape (`\M-\C-a`): consume its letter then recurse
		// onto the final target character.
		if c := l.peek(); c == 'C' || c == 'M' {
			l.advance()
			l.consumeControlMetaEscape()
			return
		}
	}
	if l.peek() != 0 {
		l.advance()
	}
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// isOctalDigit reports whether c is an octal digit (0–7).
func isOctalDigit(c byte) bool { return c >= '0' && c <= '7' }

// hexVal returns the numeric value of a single hex digit. The caller must have
// already established that c is a hex digit (isHexDigit).
func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	default: // 'A'..'F'
		return int(c-'A') + 10
	}
}

// appendUnicodeEscape resolves a `\u` escape at the cursor (the leading `\u`
// already consumed) and appends the UTF-8 encoding of each codepoint to b. Two
// forms are accepted, mirroring MRI: `\uHHHH` (exactly four hex digits) and
// `\u{H… H… …}` (one or more whitespace-separated codepoints). Malformed input
// (MRI raises a SyntaxError) is handled gracefully — only the well-formed
// prefix contributes bytes — since this lexer entry point has no error channel.
func (l *Lexer) appendUnicodeEscape(b []byte) []byte {
	if l.peek() == '{' {
		l.advance() // '{'
		for {
			for l.peek() == ' ' || l.peek() == '\t' {
				l.advance()
			}
			if !isHexDigit(l.peek()) {
				break
			}
			cp := 0
			for isHexDigit(l.peek()) {
				cp = cp*16 + hexVal(l.advance())
			}
			b = appendRune(b, cp)
		}
		for l.peek() != '}' && l.peek() != 0 {
			l.advance()
		}
		if l.peek() == '}' {
			l.advance()
		}
		return b
	}
	// `\uHHHH`: exactly four hex digits. With none present (MRI: SyntaxError)
	// nothing is emitted, so a stray `\u` does not inject a NUL byte.
	if !isHexDigit(l.peek()) {
		return b
	}
	cp := 0
	for i := 0; i < 4 && isHexDigit(l.peek()); i++ {
		cp = cp*16 + hexVal(l.advance())
	}
	return appendRune(b, cp)
}

// appendRune appends the UTF-8 encoding of codepoint cp to b. An out-of-range
// or surrogate value yields the U+FFFD replacement bytes, as Go's utf8 package
// does for invalid runes.
func appendRune(b []byte, cp int) []byte {
	r := rune(cp)
	if cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF) {
		r = '�'
	}
	return utf8.AppendRune(b, r)
}

// percentDelimClose returns the closing delimiter for a %-literal opener: the
// mate of a bracket pair, or the same character for a symmetric delimiter.
func percentDelimClose(open byte) byte {
	switch open {
	case '[':
		return ']'
	case '(':
		return ')'
	case '{':
		return '}'
	case '<':
		return '>'
	}
	return open
}

// percentBeginsLiteral reports whether a '%' at the cursor introduces a
// percent-literal rather than the binary modulo operator. This mirrors the
// '/' regexp-vs-division rule: a literal starts whenever a value/operand is
// expected (exprBegin). It additionally fires in command-argument position —
// just after a value (exprEnd), when the '%' has a space before it but the
// percent-kind/delimiter hugs it with no space after — so `p %w[a b]` lexes
// the argument as a literal while `a % b` and `a %b` stay modulo.
func (l *Lexer) percentBeginsLiteral(spaceBefore bool) bool {
	if l.state == exprBegin {
		return true
	}
	return spaceBefore
}

// percentDelimOK reports whether b may delimit a %-literal starting at the
// cursor. MRI accepts every non-alphanumeric ASCII character as a delimiter
// (parse.y v3_4_0, parse_percent: `if (!ISALNUM(c)) { term = c; … c = 'Q'; }`),
// but only reaches that code at expression-begin: everywhere else the op-assign
// test runs first (`if ((c = nextc(p)) == '=') … return tOP_ASGN;`). So `%=`
// opens a literal where a value is expected (`%=hey=.length`) and stays the
// modulo op-assign after one (`a %= 2`).
func (l *Lexer) percentDelimOK(b byte) bool {
	if b == '=' {
		return l.state == exprBegin
	}
	return isPercentDelim(b)
}

// atPercentArray reports whether the cursor (positioned at '%') begins a
// %w/%i array literal: the kind letter must be followed by a delimiter.
func (l *Lexer) atPercentArray() bool {
	switch l.peek2() {
	case 'w', 'i', 'W', 'I':
	default:
		return false
	}
	return l.pos+2 < len(l.src) && l.percentDelimOK(l.src[l.pos+2])
}

// lexPercentArray lexes a %w/%i/%W/%I array literal. The non-interpolating
// %w/%i forms become a WORDS/SYMBOLS token carrying both the raw body (Lit) and
// the words it splits into (Words). The interpolating %W/%I forms are spliced
// into the equivalent array of (interpolated) string/symbol elements. Bracket
// delimiters nest.
//
// A backslash escapes the character after it, which is therefore neither a
// nesting bracket nor the terminator: `%w[a\]b]` is the single word `a]b`, not
// an unterminated list (MRI parse.y, tokadd_string — the `c == '\\'` branch
// consumes the next character before the term/paren tests can see it).
func (l *Lexer) lexPercentArray(spaceBefore bool, line, col int) token.Token {
	l.advance() // %
	kind := l.advance()
	open := l.advance()
	closing := percentDelimClose(open)
	depth := 1
	var content []byte
	unterminated := token.Token{Type: token.ILLEGAL, Lit: "unterminated %-array literal", Line: line, Col: col, SpaceBefore: spaceBefore}
	for {
		c := l.peek()
		if c == 0 {
			return unterminated
		}
		if c == '\\' {
			// Keep both bytes raw; the escape is resolved when the body is
			// split into words, which is where the delimiters are still known.
			content = append(content, l.advance())
			if l.peek() == 0 {
				return unterminated
			}
			content = append(content, l.advance())
			continue
		}
		if (kind == 'W' || kind == 'I') && c == '#' && l.peek2() == '{' {
			// As in lexPercentString: an interpolation is copied verbatim so a
			// delimiter character inside it cannot close the list.
			content = append(content, l.advance(), l.advance()) // '#' '{'
			content = l.copyInterpolation(content)
			continue
		}
		if open != closing && c == open {
			depth++
		} else if c == closing {
			depth--
			if depth == 0 {
				l.advance() // closing delimiter
				break
			}
		}
		content = append(content, l.advance())
	}
	l.state = exprEnd
	if kind == 'W' || kind == 'I' {
		return l.splicePercentInterp(string(content), kind == 'I', spaceBefore, line, col)
	}
	tt := token.WORDS
	if kind == 'i' {
		tt = token.SYMBOLS
	}
	return token.Token{
		Type:        tt,
		Lit:         string(content),
		Words:       splitWordList(string(content), open, closing),
		Line:        line,
		Col:         col,
		SpaceBefore: spaceBefore,
	}
}

// isWordListSpace reports whether c separates two words of a %-list. It is
// MRI's ISSPACE: space, tab, newline, vertical tab, form feed, carriage return.
func isWordListSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// splitWordList splits the raw body of a NON-interpolating %w/%i list into its
// words, resolving escapes as MRI does (parse.y, tokadd_string with
// func = str_sword: STR_FUNC_QWORDS, no STR_FUNC_EXPAND, no STR_FUNC_ESCAPE).
//
// Two rules matter and both follow from the backslash branch being tested
// before the word-splitting one:
//
//   - Only UNESCAPED whitespace separates words. `%w[a\ b c]` is the two words
//     "a b" and "c" — the escaped space is an ordinary character of the first
//     word. (ruby -e 'p %w[a\ b c]' => ["a b", "c"])
//   - The backslash itself survives EXCEPT before whitespace, a delimiter, or
//     another backslash, where it escapes a literal character instead. So
//     `%w[a\tb]` is the four characters a \ t b and NOT a tab, while
//     `%w[a\\b]` is the three characters a \ b.
//     (ruby -e 'p %w[a\tb]' => ["a\\tb"]; ruby -e 'p %w[a\\b]' => ["a\\b"])
func splitWordList(body string, open, closing byte) []string {
	words := []string{}
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = nil
		}
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '\\' && i+1 < len(body) {
			d := body[i+1]
			switch {
			case isWordListSpace(d):
				// The backslash is dropped and the whitespace becomes a
				// literal character of the current word, never a separator.
				cur = append(cur, d)
			case d == '\\':
				cur = append(cur, '\\')
			case d == closing || (open != closing && d == open):
				cur = append(cur, d)
			default:
				// Everything else keeps the backslash verbatim; there is no
				// escape set here, only the four cases above.
				cur = append(cur, '\\', d)
			}
			i++
			continue
		}
		if isWordListSpace(c) {
			flush()
			continue
		}
		cur = append(cur, c)
	}
	flush()
	return words
}

// isPercentDelim reports whether b can open a %-literal irrespective of the
// lexer state. MRI accepts any non-alphanumeric character as the delimiter
// (`%r"..."`, `%q[...]`, `%w'a b'`, `%i<x y>`, `%(...)`, `%!...!`, `%|...|`,
// `%@...@`, …); a bracket pair nests. Excluded: alphanumerics (they would be
// the literal's body) and whitespace. `=` is state-dependent and is decided by
// percentDelimOK, which is what the call sites use.
func isPercentDelim(b byte) bool {
	switch {
	case b == 0:
		return false
	case b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v':
		return false
	case b >= '0' && b <= '9':
		return false
	case (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z'):
		return false
	case b >= 0x80:
		return false // a multi-byte UTF-8 lead is not used as a %-delimiter here
	}
	return true
}

// atPercentRXS reports whether the cursor (at '%') begins a %r (regexp),
// %x (backtick command), or %s (symbol) literal: the kind letter must be
// followed by a delimiter.
func (l *Lexer) atPercentRXS() bool {
	switch l.peek2() {
	case 'r', 'x', 's':
	default:
		return false
	}
	return l.pos+2 < len(l.src) && l.percentDelimOK(l.src[l.pos+2])
}

// lexPercentRXS lexes a %r{…}flags regexp, %x{…} backtick command, or %s{…}
// symbol literal. As with the existing /…/ regexp form, the body is kept as raw
// source (interpolation markers are not expanded here). Bracket delimiters nest;
// a backslash keeps its following byte verbatim so an escaped delimiter does not
// close the literal.
func (l *Lexer) lexPercentRXS(spaceBefore bool, line, col int) token.Token {
	l.advance() // %
	kind := l.advance()
	open := l.advance()
	closing := percentDelimClose(open)
	depth := 1
	var body []byte
	for {
		c := l.peek()
		if c == 0 {
			return token.Token{Type: token.ILLEGAL, Lit: "unterminated %-literal", Line: line, Col: col, SpaceBefore: spaceBefore}
		}
		if c == '\\' {
			l.advance()
			esc := l.peek()
			if esc == 0 {
				body = append(body, '\\')
				break
			}
			l.advance()
			switch {
			case kind == 'r':
				// %r keeps the escape pair verbatim for the regexp engine — even an
				// escaped delimiter (MRI: `%r{a\}b}.source == "a\\}b"`). The escape
				// only prevents the delimiter from closing the literal.
				body = append(body, '\\', esc)
			case esc == open || esc == closing || esc == '\\':
				// %x/%s are string-like: an escaped delimiter or backslash becomes the
				// literal character (the backslash is dropped).
				body = append(body, esc)
			default:
				body = append(body, '\\', esc)
			}
			continue
		}
		if c == '#' && l.peek2() == '{' {
			// An interpolation `#{…}` is copied verbatim; a string or nested literal
			// inside it (which may contain the delimiter character) must not close the
			// %-literal, so consume the whole brace-balanced interpolation as-is.
			body = append(body, l.advance(), l.advance()) // '#' '{'
			body = l.copyInterpolation(body)
			continue
		}
		if open != closing && c == open {
			depth++
		} else if c == closing {
			depth--
			if depth == 0 {
				l.advance() // closing delimiter
				break
			}
		}
		body = append(body, l.advance())
	}
	l.state = exprEnd
	switch kind {
	case 'r':
		var flags []byte
		for {
			c := l.peek()
			if c < 'a' || c > 'z' {
				break
			}
			l.advance()
			if c == 'i' || c == 'm' || c == 'x' || c == 'o' ||
				c == 'n' || c == 'u' || c == 'e' || c == 's' {
				flags = append(flags, c)
			}
		}
		return token.Token{Type: token.REGEXP, Lit: string(body), Flags: string(flags), Line: line, Col: col, SpaceBefore: spaceBefore}
	case 'x':
		return token.Token{Type: token.XSTRING, Lit: string(body), Line: line, Col: col, SpaceBefore: spaceBefore}
	default: // 's' — a symbol; its name is the (un-interpolated) body
		return token.Token{Type: token.SYMBOL, Lit: string(body), Line: line, Col: col, SpaceBefore: spaceBefore}
	}
}

// atPercentString reports whether the cursor (at '%') begins a %q/%Q/%(…)
// string literal: %q or %Q followed by a delimiter, or a bare % directly
// followed by a delimiter (== %Q).
func (l *Lexer) atPercentString() bool {
	if c := l.peek2(); c == 'q' || c == 'Q' {
		return l.pos+2 < len(l.src) && l.percentDelimOK(l.src[l.pos+2])
	}
	return l.percentDelimOK(l.peek2())
}

// lexPercentString lexes %q(…) (non-interpolating; only \<delim> and \\ escape),
// and %Q(…) / %(…) (interpolating, double-quote semantics). Bracket delimiters
// nest. The interpolating forms are spliced as the equivalent "…" string.
func (l *Lexer) lexPercentString(spaceBefore bool, line, col int) token.Token {
	l.advance() // %
	interp := true
	if c := l.peek(); c == 'q' || c == 'Q' {
		interp = c == 'Q'
		l.advance()
	}
	open := l.advance()
	closing := percentDelimClose(open)
	depth := 1
	var body []byte
	for {
		c := l.peek()
		if c == 0 {
			return token.Token{Type: token.ILLEGAL, Lit: "unterminated %-string literal", Line: line, Col: col, SpaceBefore: spaceBefore}
		}
		if open != closing && c == open {
			depth++
			body = append(body, l.advance())
			continue
		}
		if c == closing {
			depth--
			if depth == 0 {
				l.advance() // closing delimiter
				break
			}
			body = append(body, l.advance())
			continue
		}
		if c == '\\' { // keep escape pairs verbatim; an escaped delimiter never nests
			body = append(body, l.advance())
			if l.peek() != 0 {
				body = append(body, l.advance())
			}
			continue
		}
		if interp && c == '#' && l.peek2() == '{' {
			// MRI's tokadd_string leaves the literal scan at `#{` and hands the
			// embedded expression to the main lexer, so the terminator is never
			// looked for inside an interpolation: `%@a #{@b}@` closes on the final
			// '@', not on the one starting @b. Copy the whole brace-balanced
			// interpolation verbatim instead of scanning it for the delimiter.
			body = append(body, l.advance(), l.advance()) // '#' '{'
			body = l.copyInterpolation(body)
			continue
		}
		body = append(body, l.advance())
	}
	l.state = exprEnd
	if !interp {
		return token.Token{Type: token.STRING, Lit: unescapePercentQ(string(body), open, closing), Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// Interpolating: lex the body as the equivalent double-quoted string and
	// splice its tokens (dropping the trailing EOF) ahead of the cursor.
	hts := New(`"` + wrapHeredocDQ(string(body)) + `"`).Tokenize()
	first := hts[0]
	first.Line, first.Col, first.SpaceBefore = line, col, spaceBefore
	rest := hts[1:]
	for len(rest) > 0 && rest[len(rest)-1].Type == token.EOF {
		rest = rest[:len(rest)-1]
	}
	l.pending = append(l.pending, rest...)
	return first
}

// unescapePercentQ resolves the single-quote-style escapes of a %q body: only
// \\ and the (escaped) delimiters become literal; every other backslash stays.
func unescapePercentQ(body string, open, closing byte) string {
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			if n := body[i+1]; n == '\\' || n == open || n == closing {
				b.WriteByte(n)
				i++
				continue
			}
		}
		b.WriteByte(body[i])
	}
	return b.String()
}

// splicePercentInterp turns a %W/%I body into the tokens of the equivalent
// array literal: each whitespace-separated word becomes an interpolated string
// (for %W) or, for %I, a plain symbol when it has no interpolation else a
// `"…".to_sym`. The first token (`[`) is returned; the rest are queued.
func (l *Lexer) splicePercentInterp(content string, symbols, spaceBefore bool, line, col int) token.Token {
	toks := []token.Token{{Type: token.LBRACKET, Lit: "[", Line: line, Col: col, SpaceBefore: spaceBefore}}
	for wi, w := range splitPercentWords(content) {
		if wi > 0 {
			toks = append(toks, token.Token{Type: token.COMMA, Lit: ",", Line: line, Col: col})
		}
		if symbols && !strings.Contains(w, "#{") {
			toks = append(toks, token.Token{Type: token.SYMBOL, Lit: unescapeInterpWord(w), Line: line, Col: col})
			continue
		}
		for _, t := range New(`"` + wrapHeredocDQ(w) + `"`).Tokenize() {
			if t.Type != token.EOF {
				toks = append(toks, t)
			}
		}
		if symbols {
			toks = append(toks,
				token.Token{Type: token.DOT, Lit: ".", Line: line, Col: col},
				token.Token{Type: token.IDENT, Lit: "to_sym", Line: line, Col: col})
		}
	}
	toks = append(toks, token.Token{Type: token.RBRACKET, Lit: "]", Line: line, Col: col})
	l.pending = append(l.pending, toks[1:]...)
	return toks[0]
}

// unescapeInterpWord resolves the escapes of a %I word that carries no
// interpolation, so `%I[a\ b]` is the symbol :"a b" and not the four characters
// a \ space b. A %I list interpolates, so its escape set is the double-quoted
// one; the word is re-lexed as a double-quoted string to reuse that decoder.
// (ruby -e 'p %I[a\ b]' => [:"a b"])
func unescapeInterpWord(w string) string {
	if !strings.Contains(w, `\`) {
		return w
	}
	// The caller has already established that the word holds no interpolation,
	// and the list scanner never leaves an unpaired backslash in it, so the
	// re-lex always yields one string token followed by EOF.
	return New(`"` + wrapHeredocDQ(w) + `"`).Tokenize()[0].Lit
}

// splitPercentWords splits a %W/%I body on whitespace, keeping whitespace that
// is escaped, or that falls inside a #{…} interpolation, as part of the word.
//
// Escapes are left in place rather than resolved: each word is re-lexed as a
// double-quoted string, whose decoder already implements the full escape set
// MRI applies to an interpolating list (parse.y, str_dword: read_escape). The
// one divergence is a backslash before a newline — MRI's QWORDS test precedes
// its EXPAND test, so in %W that is a literal newline rather than the line
// continuation it would be in a string — so it is rewritten to `\n` here.
// (ruby -e 'p %W[a\<newline>b]' => ["a\nb"])
func splitPercentWords(s string) []string {
	var words []string
	var cur []byte
	depth := 0
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = nil
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if depth == 0 && c == '\\' && i+1 < len(s) {
			if d := s[i+1]; d == '\n' {
				cur = append(cur, '\\', 'n')
			} else {
				cur = append(cur, '\\', d)
			}
			i++
			continue
		}
		if depth == 0 && isWordListSpace(c) {
			flush()
			continue
		}
		if c == '#' && i+1 < len(s) && s[i+1] == '{' {
			depth++
			cur = append(cur, '#', '{')
			i++
			continue
		}
		if depth > 0 {
			switch c {
			case '{':
				depth++
			case '}':
				depth--
			}
		}
		cur = append(cur, c)
	}
	flush()
	return words
}

// atHeredoc reports whether the `<<` just consumed begins a heredoc rather than
// the shift/append operator. A heredoc is recognised only where a value is
// expected (expression-begin, or a command argument signalled by a space before
// `<<`); the marker must be a quote, or — for the bare `<<ID` form — an
// uppercase/underscore-led identifier (the `<<-`/`<<~` forms accept any
// identifier). This keeps `a << b` a shift while accepting the usual `<<HEREDOC`,
// `puts <<~SQL`, etc.
func (l *Lexer) atHeredoc(spaceBefore bool) bool {
	if l.state != exprBegin && !spaceBefore {
		return false
	}
	p := l.pos
	if p < len(l.src) && (l.src[p] == '-' || l.src[p] == '~') {
		p++
		if p >= len(l.src) {
			return false
		}
		c := l.src[p]
		return c == '"' || c == '\'' || isIdentStart(c)
	}
	if p >= len(l.src) {
		return false
	}
	c := l.src[p]
	return c == '"' || c == '\'' || (c >= 'A' && c <= 'Z') || c == '_'
}

// lexHeredoc lexes a heredoc starting just after `<<`. It parses the marker
// (optional `-`/`~`, optional quoting, the terminator), collects the body from
// the following lines, applies squiggly dedent, and yields the string value: a
// single STRING for a non-interpolating (`'TERM'`) body, or the tokens of the
// equivalent double-quoted string (spliced through l.pending) for an
// interpolating one. The body source is skipped when the current line's newline
// is reached.
func (l *Lexer) lexHeredoc(spaceBefore bool, line, col int) token.Token {
	squiggly := false
	indented := false
	if c := l.peek(); c == '-' || c == '~' {
		l.advance()
		indented = true
		squiggly = c == '~'
	}
	interp := true
	var quote byte
	if c := l.peek(); c == '"' || c == '\'' {
		quote = l.advance()
		interp = quote != '\''
	}
	var term []byte
	for {
		c := l.peek()
		if c == 0 || c == '\n' {
			break
		}
		if quote != 0 {
			if c == quote {
				l.advance()
				break
			}
		} else if !isIdentPart(c) {
			break
		}
		term = append(term, l.advance())
	}
	terminator := string(term)

	bodyStart := l.htResume
	if bodyStart == 0 {
		bodyStart = l.indexAfterNextNewline(l.pos)
	}
	body, postHeredoc := collectHeredoc(l.src, bodyStart, terminator, indented)
	if squiggly {
		body = squiggleDedent(body)
	}
	l.htLines += countByte(l.src[bodyStart:postHeredoc], '\n')
	l.htResume = postHeredoc

	l.state = exprEnd
	if !interp {
		return token.Token{Type: token.STRING, Lit: body, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	// Interpolating: lex the body as the equivalent double-quoted string and
	// splice its tokens (dropping the trailing EOF) ahead of the cursor.
	hts := New(`"` + wrapHeredocDQ(body) + `"`).Tokenize()
	first := hts[0]
	first.Line, first.Col, first.SpaceBefore = line, col, spaceBefore
	rest := hts[1:]
	for len(rest) > 0 && rest[len(rest)-1].Type == token.EOF {
		rest = rest[:len(rest)-1]
	}
	l.pending = append(l.pending, rest...)
	return first
}

// indexAfterNextNewline returns the index just past the next '\n' at or after p,
// or len(src) when there is none (the heredoc body runs to end of input).
func (l *Lexer) indexAfterNextNewline(p int) int {
	for i := p; i < len(l.src); i++ {
		if l.src[i] == '\n' {
			return i + 1
		}
	}
	return len(l.src)
}

// collectHeredoc gathers body lines from start until a line equal to terminator
// (leading whitespace allowed when indented). It returns the body text (the
// body lines with their newlines) and the index just past the terminator line.
func collectHeredoc(src []byte, start int, terminator string, indented bool) (string, int) {
	i := start
	var b []byte
	for i < len(src) {
		j := i
		for j < len(src) && src[j] != '\n' {
			j++
		}
		if isTerminatorLine(src[i:j], terminator, indented) {
			if j < len(src) {
				j++ // skip the terminator's own newline
			}
			return string(b), j
		}
		b = append(b, src[i:j]...)
		if j < len(src) {
			b = append(b, '\n')
		}
		if j >= len(src) {
			break
		}
		i = j + 1
	}
	return string(b), len(src)
}

// isTerminatorLine reports whether line is the heredoc terminator (after
// stripping leading whitespace when indented, and tolerating a trailing CR).
func isTerminatorLine(line []byte, terminator string, indented bool) bool {
	s := line
	if indented {
		k := 0
		for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
			k++
		}
		s = s[k:]
	}
	if len(s) > 0 && s[len(s)-1] == '\r' {
		s = s[:len(s)-1]
	}
	return string(s) == terminator
}

// squiggleDedent removes the common leading whitespace of the non-blank body
// lines (the `<<~` form), as Ruby does.
func squiggleDedent(body string) string {
	lines := strings.Split(body, "\n")
	minIndent := -1
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		ind := len(ln) - len(strings.TrimLeft(ln, " \t"))
		if minIndent < 0 || ind < minIndent {
			minIndent = ind
		}
	}
	if minIndent <= 0 {
		return body
	}
	for i, ln := range lines {
		if len(ln) >= minIndent {
			lines[i] = ln[minIndent:]
		} else {
			lines[i] = strings.TrimLeft(ln, " \t")
		}
	}
	return strings.Join(lines, "\n")
}

// wrapHeredocDQ escapes a heredoc body for embedding inside `"..."`: backslash
// escapes are preserved, and only a `"` that sits in literal text (outside an
// `#{…}` interpolation) is escaped — a `"` inside an interpolation belongs to
// the embedded expression and must pass through so the body lexes exactly like
// a double-quoted string.
func wrapHeredocDQ(body string) string {
	var b strings.Builder
	depth := 0       // brace nesting inside an active #{ … }
	escaped := false // the previous byte was a backslash escaping this one
	for i := 0; i < len(body); i++ {
		c := body[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			continue
		}
		if depth > 0 {
			switch c {
			case '{':
				depth++
			case '}':
				depth--
			}
			b.WriteByte(c)
			continue
		}
		switch {
		case c == '\\':
			escaped = true
			b.WriteByte(c)
		case c == '#' && i+1 < len(body) && body[i+1] == '{':
			b.WriteString("#{")
			i++
			depth = 1
		case c == '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// countByte counts occurrences of b in s.
func countByte(s []byte, b byte) int {
	n := 0
	for _, c := range s {
		if c == b {
			n++
		}
	}
	return n
}

func (l *Lexer) lexString(spaceBefore bool, line, col int) token.Token {
	l.advance() // opening quote
	lit, interp := l.scanStringSegment()
	if !interp {
		l.state = exprEnd
		return token.Token{Type: token.STRING, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
	}
	l.interpBraces = append(l.interpBraces, 0)
	l.state = exprBegin
	return token.Token{Type: token.STRBEG, Lit: lit, Line: line, Col: col, SpaceBefore: spaceBefore}
}

// lexSingleQuote lexes a single-quoted string. It does not interpolate; the
// only escapes are \' (a literal quote) and \\ (a literal backslash) — every
// other character, including a backslash before anything else, is taken
// verbatim, exactly as in MRI. It emits a finished STRING token.
func (l *Lexer) lexSingleQuote(spaceBefore bool, line, col int) token.Token {
	l.advance() // opening quote
	var b []byte
	for {
		c := l.peek()
		if c == 0 {
			return token.Token{Type: token.ILLEGAL, Lit: "unterminated string literal", Line: line, Col: col, SpaceBefore: spaceBefore}
		}
		if c == '\'' {
			l.advance() // closing quote
			break
		}
		if c == '\\' && (l.peek2() == '\'' || l.peek2() == '\\') {
			l.advance() // backslash
			b = append(b, l.advance())
			continue
		}
		b = append(b, l.advance())
	}
	l.state = exprEnd
	return token.Token{Type: token.STRING, Lit: string(b), Line: line, Col: col, SpaceBefore: spaceBefore}
}

// lexBacktick lexes a `cmd` command literal (cursor on the opening backtick),
// the same node `%x{…}` produces: a single XSTRING whose Lit is the raw command
// source. As with the %x form the body is kept verbatim (interpolation markers
// are not expanded here); a backslash keeps its following byte so an escaped
// backtick does not close the literal.
func (l *Lexer) lexBacktick(spaceBefore bool, line, col int) token.Token {
	l.advance() // opening backtick
	var body []byte
	for {
		c := l.peek()
		if c == 0 {
			return token.Token{Type: token.ILLEGAL, Lit: "unterminated command literal", Line: line, Col: col, SpaceBefore: spaceBefore}
		}
		if c == '`' {
			l.advance() // closing backtick
			break
		}
		if c == '\\' {
			l.advance()
			esc := l.peek()
			if esc == 0 {
				// A backslash at end of input leaves the literal unterminated.
				return token.Token{Type: token.ILLEGAL, Lit: "unterminated command literal", Line: line, Col: col, SpaceBefore: spaceBefore}
			}
			l.advance()
			if esc == '`' || esc == '\\' {
				body = append(body, esc) // \` and \\ → literal char
			} else {
				body = append(body, '\\', esc)
			}
			continue
		}
		body = append(body, l.advance())
	}
	l.state = exprEnd
	return token.Token{Type: token.XSTRING, Lit: string(body), Line: line, Col: col, SpaceBefore: spaceBefore}
}

// continueString resumes lexing a string after an interpolation's closing '}',
// returning STRMID if another interpolation follows or STREND at the close.
func (l *Lexer) continueString(line, col int) token.Token {
	lit, interp := l.scanStringSegment()
	if interp {
		l.interpBraces = append(l.interpBraces, 0)
		l.state = exprBegin
		return token.Token{Type: token.STRMID, Lit: lit, Line: line, Col: col}
	}
	l.state = exprEnd
	return token.Token{Type: token.STREND, Lit: lit, Line: line, Col: col}
}

// scanStringSegment reads a run of string content (with escapes) up to the
// closing quote (consumed) or an unescaped "#{" (consumed); the bool reports
// whether an interpolation follows.
func (l *Lexer) scanStringSegment() (string, bool) {
	var b []byte
	for {
		c := l.peek()
		if c == 0 || c == '"' {
			if c == '"' {
				l.advance()
			}
			return string(b), false
		}
		if c == '#' && l.peek2() == '{' {
			l.advance()
			l.advance()
			return string(b), true
		}
		if c == '\\' {
			l.advance()
			esc := l.advance()
			switch esc {
			case '\n':
				// Line continuation: a backslash immediately before a newline
				// removes BOTH the backslash and the newline (MRI). This is the
				// interpolating-string path (double-quoted, %Q/%(), and the
				// interpolating heredocs, which are all re-lexed through here);
				// single-quoted / %q / non-interpolating heredocs keep the
				// backslash+newline verbatim and never reach this decoder.
			case '\r':
				// CRLF form of a line continuation (`\<CR><LF>`): strip both the
				// CR and the LF. A lone `\<CR>` is not a continuation — MRI drops
				// the backslash but keeps the carriage return.
				if l.peek() == '\n' {
					l.advance()
				} else {
					b = append(b, '\r')
				}
			case 'n':
				b = append(b, '\n')
			case 't':
				b = append(b, '\t')
			case 'r':
				b = append(b, '\r')
			case 'a':
				b = append(b, 0x07)
			case 'b':
				b = append(b, 0x08)
			case 'v':
				b = append(b, 0x0b)
			case 'f':
				b = append(b, 0x0c)
			case 's':
				b = append(b, ' ')
			case '\\':
				b = append(b, '\\')
			case '"':
				b = append(b, '"')
			case 'e':
				b = append(b, 0x1b)
			case 'x':
				// `\xHH`: 1–2 hex digits, greedy. MRI requires at least one hex
				// digit (`\x`/`\xZ` is a SyntaxError); lacking an error channel
				// here we fall back to emitting a literal 'x' so the byte stream
				// stays well-defined.
				if !isHexDigit(l.peek()) {
					b = append(b, 'x')
					continue
				}
				v := hexVal(l.advance())
				if isHexDigit(l.peek()) {
					v = v*16 + hexVal(l.advance())
				}
				b = append(b, byte(v))
			case '0', '1', '2', '3', '4', '5', '6', '7':
				// `\NNN` octal: 1–3 octal digits, greedy; the leading digit was
				// consumed as `esc`. The value is masked to a single byte
				// (MRI: `\400` → byte 0x00).
				v := int(esc - '0')
				for i := 0; i < 2 && isOctalDigit(l.peek()); i++ {
					v = v*8 + int(l.advance()-'0')
				}
				b = append(b, byte(v))
			case 'u':
				// `\uHHHH` (exactly four hex digits) or `\u{H… H… …}` (one or
				// more whitespace-separated codepoints). Each codepoint is
				// emitted as UTF-8, matching MRI's `.bytes`.
				b = l.appendUnicodeEscape(b)
			default:
				b = append(b, esc)
			}
			continue
		}
		b = append(b, l.advance())
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isIdentStart reports whether c can begin an identifier. Besides ASCII letters
// and `_`, any byte >= 0x80 — a UTF-8 multi-byte lead/continuation byte — counts,
// so Unicode identifiers (`def なまえ`, `weird = Weird.create(なまえ: …)`) lex as one
// IDENT, matching Ruby's acceptance of non-ASCII characters in names.
func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
func isIdentPart(c byte) bool { return isIdentStart(c) || isDigit(c) }

// isSpecialGvar reports whether c is one of Ruby's single-character special
// global-variable names that follow `$` (e.g. $! $@ $/ $\ $; $, $. $< $> $?
// $* $$ $: $" $+ $~ $& $` $'). The digit case ($1.., $0) is handled separately.
func isSpecialGvar(c byte) bool {
	switch c {
	case '~', '&', '`', '\'', '!', '@', '/', '\\', ';', ',', '.',
		'<', '>', '?', '*', '$', ':', '"', '+', '=':
		return true
	}
	return false
}

func stripUnderscores(s string) string {
	if !hasUnderscore(s) {
		return s
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '_' {
			b = append(b, s[i])
		}
	}
	return string(b)
}

func hasUnderscore(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '_' {
			return true
		}
	}
	return false
}
