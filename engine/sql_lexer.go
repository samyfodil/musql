// This file implements a small tokenizer for the SQL subset this package
// executes (see query.go for the supported grammar). It is shared by the
// SELECT parser (sql_parser.go) and the CREATE TABLE column-info parser used
// to recover column names/types/affinity from sqlite_schema's SQL text.
package engine

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

// tokKind identifies the lexical category of a token.
type tokKind uint8

const (
	tkEOF    tokKind = iota
	tkIdent          // bare or quoted identifier/keyword (case preserved in text)
	tkNumber         // integer or real literal, as written (e.g. "123", "1.5e10")
	tkString         // 'single quoted' string literal, decoded (escapes resolved)
	tkBlob           // X'...' blob literal, decoded
	tkPunct          // operator/punctuation: one of ( ) , . ; + - * / % || < <= > >= = == != <> -> ->> ~
	tkParam          // bound-parameter placeholder: "?", "?NNN", ":name", "@name", or "$name" (text carries the raw spelling, sigil included)
)

// token is one lexical token. Start/End are byte offsets into the original
// source string spanning the raw token text (including quotes for
// string/blob/quoted-identifier tokens); they let the parser recover
// verbatim source text for an expression, which SQLite uses as the default
// name of an unaliased result column.
type token struct {
	kind   tokKind
	quoted bool // tkIdent only: true for a "...", `...`, or [...] spelling
	// dquoted is quoted narrowed to double-quote spelling alone: a "..."-spelled
	// identifier that resolves to no column becomes a string literal, while
	// `...` and [...] stay hard column references. See ColumnExpr.FallbackLiteral.
	dquoted bool
	text    string // ident name / number literal text / punctuation text
	str     string // decoded value, tkString and tkBlob only
	Start   int
	End     int
}

// upper returns text upper-cased for case-insensitive keyword comparison,
// using ASCII-only folding (not strings.ToUpper). C SQLite folds through a
// 256-byte table where only a-z move and bytes >= 0x80 map to themselves.
func (t token) upper() string { return asciiUpper(t.text) }

// isKw reports t.upper() == kw for an upper-case kw, without the copy upper
// makes of a lower-case word.
func (t token) isKw(kw string) bool {
	if len(t.text) != len(kw) {
		return false
	}
	for i := 0; i < len(kw); i++ {
		c := t.text[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != kw[i] {
			return false
		}
	}
	return true
}

// keywordSet is a map of upper-case keywords indexed by length, so a token is
// tested against the few words of its own length by isKw rather than folded and
// hashed. A word longer than byLen holds is looked up in the map.
type keywordSet struct {
	m     map[string]bool
	byLen [16][]string
	long  bool // some word is too long for byLen
}

func newKeywordSet(m map[string]bool) *keywordSet {
	s := &keywordSet{m: m}
	for kw := range m {
		if len(kw) < len(s.byLen) {
			s.byLen[len(kw)] = append(s.byLen[len(kw)], kw)
		} else {
			s.long = true
		}
	}
	return s
}

// in reports s.m[t.upper()].
func (t token) in(s *keywordSet) bool {
	if len(t.text) >= len(s.byLen) {
		return s.long && s.m[t.upper()]
	}
	for _, kw := range s.byLen[len(t.text)] {
		if t.isKw(kw) {
			return true
		}
	}
	return false
}

// asciiUpper folds a-z to uppercase; every other byte is unchanged. Returns s
// unchanged when nothing moves, saving allocation for already-uppercase keywords.
func asciiUpper(s string) string {
	i := 0
	for ; i < len(s); i++ {
		if c := s[i]; c >= 'a' && c <= 'z' {
			break
		}
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if c := b[i]; c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

// lex tokenizes s, returning tokens terminated by a single tkEOF token.
// lexQuoted reads a quoted literal or identifier whose body starts at s[j],
// up to its closer; with double set, a doubled closer stands for one. It
// returns the body and the index past the closer, or false when the closer
// never comes. A body with no doubled closer -- nearly all of them -- is a
// substring of s, found with IndexByte rather than copied a byte at a time,
// which is what a statement carrying long literals (a vector('[...]') per
// row) spends its parse on.
func lexQuoted(s string, j int, closer byte, double bool) (string, int, bool) {
	start := j
	var esc []byte // the body so far, once an escape has made it differ from s
	for {
		k := strings.IndexByte(s[j:], closer)
		if k < 0 {
			return "", 0, false
		}
		j += k
		if double && j+1 < len(s) && s[j+1] == closer {
			esc = append(esc, s[start:j+1]...)
			j += 2
			start = j
			continue
		}
		if esc == nil {
			return s[start:j], j + 1, true
		}
		return string(append(esc, s[start:j]...)), j + 1, true
	}
}

// lexLast is the tokens of the last long text lexed. A statement of megabytes
// of literals is lexed once to find out what it is, once more to count its
// parameters, and again to compile it, each time for the same text; its tokens
// are read, never changed, so the three share one. Keyed by the text. The
// slice is handed out with no spare capacity, so an append to it is a copy.
var lexLast = &lexSlots{slots: make([]atomic.Pointer[lexEntry], 1)}

// lexMid is lexLast for a text too long for lexKept and too short for
// lexLast, with a few slots: some readers lex a statement trimmed and some as
// given, which would take turns in one.
var lexMid = &lexSlots{slots: make([]atomic.Pointer[lexEntry], 4)}

// lexLong is lexLast for a text up to lexLongMax, with a slot for each of the
// two spellings. Over it the one slot stays, so at most one text's tokens of
// megabytes are held.
var lexLong = &lexSlots{slots: make([]atomic.Pointer[lexEntry], 2)}

const lexLongMax = 1 << 20

// lexShort is lexLast for a text too short for lexKept, whose lock and map
// cost more than its lex: each classifier a statement passes lexes it again.
var lexShort = &lexSlots{slots: make([]atomic.Pointer[lexEntry], 2)}

type lexSlots struct {
	slots []atomic.Pointer[lexEntry]
	next  atomic.Uint32
}

func (l *lexSlots) lex(s string) ([]token, error) {
	for i := range l.slots {
		if e := l.slots[i].Load(); e != nil && e.sql == s {
			return e.toks[:len(e.toks):len(e.toks)], nil
		}
	}
	toks, err := lexUncached(s)
	if err != nil {
		return toks, err
	}
	l.slots[l.next.Add(1)%uint32(len(l.slots))].Store(&lexEntry{sql: s, toks: toks[:len(toks):len(toks)]})
	return toks[:len(toks):len(toks)], nil
}

type lexEntry struct {
	sql  string
	toks []token
}

// lexShareMin and lexShareMax bound the texts lex remembers: under the first
// a lex is cheaper than the comparison, over the second the tokens are not
// worth holding on to.
const (
	lexShareMin = 16 << 10
	lexShareMax = 16 << 20
)

// lexKept is the tokens of the short texts lexed lately. A table's or view's
// schema text is lexed again by each helper that reads it, a hundred times for
// one cold statement over a few views; a statement's own text is lexed by each
// classifier before it is compiled. Like lexLast it hands out slices with no
// spare capacity. Emptied when full, so it holds at most lexKeepN texts.
var lexKept struct {
	mu sync.Mutex
	m  map[string][]token
}

const (
	lexKeepMin = 32
	lexKeepMax = 4 << 10
	lexKeepN   = 128
)

func lex(s string) ([]token, error) {
	if len(s) < lexKeepMin {
		return lexShort.lex(s)
	}
	if len(s) >= lexKeepMin && len(s) <= lexKeepMax {
		return lexKeep(s)
	}
	if len(s) > lexKeepMax && len(s) < lexShareMin {
		return lexMid.lex(s)
	}
	if len(s) < lexShareMin || len(s) > lexShareMax {
		return lexUncached(s)
	}
	if len(s) <= lexLongMax {
		return lexLong.lex(s)
	}
	return lexLast.lex(s)
}

func lexKeep(s string) ([]token, error) {
	lexKept.mu.Lock()
	toks, ok := lexKept.m[s]
	lexKept.mu.Unlock()
	if ok {
		return toks, nil
	}
	// Its own copy, which the tokens' texts point into: s may be a slice of a
	// much longer script, which they would otherwise keep alive.
	own := strings.Clone(s)
	toks, err := lexUncached(own)
	if err != nil {
		return toks, err
	}
	toks = toks[:len(toks):len(toks)]
	lexKept.mu.Lock()
	if lexKept.m == nil || len(lexKept.m) >= lexKeepN {
		lexKept.m = make(map[string][]token, lexKeepN)
	}
	lexKept.m[own] = toks
	lexKept.mu.Unlock()
	return toks, nil
}

// scratchToks lends token buffers to parses whose results hold no token:
// opening a database lexes every CREATE text once, and those tokens die with
// the parse instead of being kept by lexKeep.
var scratchToks = sync.Pool{New: func() any { return new([]token) }}

// lexScratch lexes s into a pooled buffer; releaseScratch returns it once
// nothing reads the tokens.
func lexScratch(s string) ([]token, *[]token, error) {
	b := scratchToks.Get().(*[]token)
	toks, err := lexInto(*b, s)
	return toks, b, err
}

func releaseScratch(b *[]token, toks []token) {
	if cap(toks) > 1<<14 {
		return
	}
	*b = toks[:0]
	scratchToks.Put(b)
}

func lexUncached(s string) ([]token, error) {
	// Pre-sized for typical SQL token density, capped: a statement made of
	// long literals (rows of vector('[...]')) has far fewer tokens than its
	// length suggests, and an uncapped guess zeroed megabytes per statement.
	// append grows it past the cap when a statement needs more. TPC-H and
	// TPC-DS queries and schemas run six to eight bytes a token.
	return lexInto(make([]token, 0, min(len(s)/6, 4096)+8), s)
}

// lexInto is lexUncached appending to toks[:0].
func lexInto(toks []token, s string) ([]token, error) {
	toks = toks[:0]
	n := len(s)
	i := 0

	isIdentStart := func(c byte) bool {
		return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
	}
	isIdentCont := func(c byte) bool {
		return isIdentStart(c) || (c >= '0' && c <= '9')
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }

	for i < n {
		c := s[i]
		start := i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			i++

		case c == '-' && i+1 < n && s[i+1] == '-': // line comment
			for i < n && s[i] != '\n' {
				i++
			}

		// Bare "/*" with no third byte is not a comment but operators, which errors.
		// Requiring a third byte here handles that distinction.
		case c == '/' && i+2 < n && s[i+1] == '*': // block comment
			// An unterminated block comment runs to end of input and is not an error.
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				i = n
				break
			}
			i = i + 2 + j + 2

		case (c == 'x' || c == 'X') && i+1 < n && s[i+1] == '\'':
			j := i + 2
			hstart := j
			for j < n && s[j] != '\'' {
				j++
			}
			if j >= n {
				return nil, fmt.Errorf("engine: unterminated blob literal")
			}
			hexStr := s[hstart:j]
			if len(hexStr)%2 != 0 {
				return nil, fmt.Errorf("engine: blob literal %q has an odd number of hex digits", hexStr)
			}
			var b strings.Builder
			b.Grow(len(hexStr) / 2)
			for k := 0; k < len(hexStr)/2; k++ {
				hi, ok1 := hexDigit(hexStr[2*k])
				lo, ok2 := hexDigit(hexStr[2*k+1])
				if !ok1 || !ok2 {
					return nil, fmt.Errorf("engine: invalid hex digit in blob literal %q", hexStr)
				}
				b.WriteByte(hi<<4 | lo)
			}
			i = j + 1
			toks = append(toks, token{kind: tkBlob, str: b.String(), Start: start, End: i})

		case c == '\'': // string literal; '' escapes a literal quote
			lit, j, ok := lexQuoted(s, i+1, '\'', true)
			if !ok {
				return nil, fmt.Errorf("engine: unterminated string literal")
			}
			i = j
			toks = append(toks, token{kind: tkString, str: lit, Start: start, End: i})

		case c == '"' || c == '`' || c == '[': // quoted identifiers
			closer := byte('"')
			doubleEscape := true
			switch c {
			case '`':
				closer = '`'
			case '[':
				closer = ']'
				doubleEscape = false
			}
			text, j, ok := lexQuoted(s, i+1, closer, doubleEscape)
			if !ok {
				return nil, fmt.Errorf("engine: unterminated quoted identifier")
			}
			i = j
			toks = append(toks, token{kind: tkIdent, text: text, quoted: true, dquoted: closer == '"', Start: start, End: i})

		case c == '0' && i+1 < n && (s[i+1] == 'x' || s[i+1] == 'X'):
			// Hexadecimal integer literal: "0x"/"0X" followed by hex digits.
			// Checked before the general digit case so "0x..." doesn't fall into
			// decimal scanning. If followed by an identifier byte, it's an error.
			j := i + 2
			for j < n {
				if _, ok := hexDigit(s[j]); !ok {
					if s[j] == digitSeparator {
						j++
						continue
					}
					break
				}
				j++
			}
			if j == i+2 || (j < n && isIdentCont(s[j])) {
				k := j
				for k < n && isIdentCont(s[k]) {
					k++
				}
				return nil, fmt.Errorf("engine: unrecognized token: %q", s[start:k])
			}
			text, serr := dequoteNumber(s[start:j], true)
			if serr != nil {
				return nil, serr
			}
			i = j
			toks = append(toks, token{kind: tkNumber, text: text, Start: start, End: i})

		case isDigit(c) || (c == '.' && i+1 < n && isDigit(s[i+1])):
			j := i
			digits := func() {
				for j < n && (isDigit(s[j]) || s[j] == digitSeparator) {
					j++
				}
			}
			digits()
			if j < n && s[j] == '.' {
				j++
				digits()
			}
			if j < n && (s[j] == 'e' || s[j] == 'E') {
				k := j + 1
				if k < n && (s[k] == '+' || s[k] == '-') {
					k++
				}
				if k < n && isDigit(s[k]) {
					j = k
					digits()
				}
			}
			// A numeric literal immediately followed by an identifier-start
			// character without separator ("123abc", "1.5e10x") is a lex error.
			if j < n && isIdentStart(s[j]) {
				k := j
				for k < n && isIdentCont(s[k]) {
					k++
				}
				return nil, fmt.Errorf("engine: unrecognized token: %q", s[start:k])
			}
			text, serr := dequoteNumber(s[start:j], false)
			if serr != nil {
				return nil, serr
			}
			i = j
			toks = append(toks, token{kind: tkNumber, text: text, Start: start, End: i})

		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentCont(s[j]) {
				j++
			}
			i = j
			toks = append(toks, token{kind: tkIdent, text: s[start:i], Start: start, End: i})

		case c == '?': // anonymous "?" or explicitly-numbered "?NNN"
			j := i + 1
			for j < n && isDigit(s[j]) {
				j++
			}
			i = j
			toks = append(toks, token{kind: tkParam, text: s[start:i], Start: start, End: i})

		case (c == ':' || c == '@' || c == '$') && i+1 < n && isIdentStart(s[i+1]):
			// Named parameter: ":name", "@name", or "$name" (TCL forms not supported).
			j := i + 1
			for j < n && isIdentCont(s[j]) {
				j++
			}
			i = j
			toks = append(toks, token{kind: tkParam, text: s[start:i], Start: start, End: i})

		default:
			// "->>" is checked before "->" to match the longer token first.
			if i+3 <= n && s[i:i+3] == "->>" {
				i += 3
				toks = append(toks, token{kind: tkPunct, text: "->>", Start: start, End: i})
				continue
			}
			two := ""
			if i+2 <= n {
				two = s[i : i+2]
			}
			switch two {
			case "<=", ">=", "==", "!=", "<>", "||", "->", "<<", ">>":
				i += 2
				toks = append(toks, token{kind: tkPunct, text: two, Start: start, End: i})
			default:
				if strings.IndexByte("()+-*/%,.;<>=~&|", c) < 0 {
					return nil, fmt.Errorf("engine: unrecognized token: \"%c\"", c)
				}
				i++
				toks = append(toks, token{kind: tkPunct, text: string(c), Start: start, End: i})
			}
		}
	}
	toks = append(toks, token{kind: tkEOF, Start: n, End: n})
	return toks, nil
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// SplitStatements splits a SQL script into individual statements in order.
// Splitting cannot be done by text alone: the lexer is required because a
// semicolon inside a string literal, quoted identifier, or comment is not a
// boundary. Trigger bodies are tracked: semicolons inside a trigger body do
// not end the statement. Empty statements produce no entry.
func SplitStatements(sqlText string) ([]string, error) {
	toks, err := lex(sqlText)
	if err != nil {
		return nil, err
	}
	var out []string
	first := -1 // index into toks of the current statement's first token
	inBody := false
	sawBegin := false
	depth := 0
	flush := func(end int) {
		if first >= 0 {
			out = append(out, sqlText[toks[first].Start:end])
		}
		first, inBody, sawBegin, depth = -1, false, false, 0
	}
	for i, t := range toks {
		if t.kind == tkEOF {
			break
		}
		if t.kind == tkPunct && t.text == ";" {
			if !inBody {
				flush(t.Start)
			}
			continue
		}
		if first < 0 {
			first = i
			// A CREATE [OR REPLACE] [TEMP|TEMPORARY] TRIGGER, EXPLAINed or not,
			// opens a body whose own ";"s must not split the script.
			c := i
			if t.kind == tkIdent && !t.quoted && t.isKw("EXPLAIN") {
				c++
				if c+1 < len(toks) && toks[c].kind == tkIdent && !toks[c].quoted && toks[c].isKw("QUERY") {
					c += 2
				}
			}
			if c < len(toks) && toks[c].kind == tkIdent && !toks[c].quoted && toks[c].isKw("CREATE") {
				for j := c + 1; j < len(toks) && j <= c+4; j++ {
					if toks[j].kind != tkIdent || toks[j].quoted {
						break
					}
					u := toks[j].upper()
					if u == "TRIGGER" {
						inBody = true
						break
					}
					if u != "TEMP" && u != "TEMPORARY" && u != "OR" && u != "REPLACE" {
						break
					}
				}
			}
		}
		if inBody && t.kind == tkIdent && !t.quoted {
			switch t.upper() {
			case "BEGIN":
				// The body's BEGIN. Nothing before it is counted.
				sawBegin = true
				depth++
			case "CASE":
				if sawBegin {
					depth++
				}
			case "END":
				if sawBegin {
					if depth--; depth <= 0 {
						inBody = false
					}
				}
			}
		}
	}
	// Whitespace before a ";" can be part of the stored schema text, so only a
	// last statement's with no ";" is trimmed, and only after an earlier one.
	if len(out) > 0 {
		flush(len(strings.TrimRight(sqlText, sqlSpaces)))
	} else {
		flush(len(sqlText))
	}
	return out, nil
}

// MayBeScript reports whether query MIGHT need splitting: a ";" with anything
// other than whitespace after it, a further ";" (an empty statement) included.
// Deliberately crude -- it cannot tell a separator from a ";" inside a string
// literal, and does not try, because its only job is to decide whether the
// real (lexing) splitter is worth running. A false positive costs one lex; a
// false negative is impossible, since every separator is a literal ";" byte.
func MayBeScript(query string) bool {
	// IndexByte scans a block at a time: a statement can be megabytes of
	// literal text with no ';' in it at all.
	i := strings.IndexByte(query, ';')
	if i < 0 {
		return false
	}
	for j := i + 1; j < len(query); j++ {
		switch query[j] {
		case ' ', '\t', '\r', '\n':
		default:
			return true
		}
	}
	return false
}

// FirstStatement is the statement sqlite3_prepare compiles from sqlText: the
// first that is not empty. The text after it is not read, so it need not even
// lex. ok is false when there is none.
func FirstStatement(sqlText string) (first string, ok bool) {
	stmts, err := SplitStatements(sqlText)
	if err == nil {
		if len(stmts) == 0 {
			return "", false
		}
		return stmts[0], true
	}
	for end := 0; ; {
		i := strings.IndexByte(sqlText[end:], ';')
		if i < 0 {
			return "", false
		}
		end += i + 1
		// A word put after this ";" is a statement of its own only if the ";"
		// ended one.
		if stmts, err := SplitStatements(sqlText[:end] + "x"); err == nil && len(stmts) > 1 {
			return stmts[0], true
		}
	}
}

// withoutEmptyStatements drops the empty statements around sqlText's one
// statement, which sqlite3_exec skips, and keeps that statement's own ";". A
// text of several statements is returned as it is. ok is false when every
// statement is empty.
func withoutEmptyStatements(sqlText string) (string, bool) {
	if !MayBeScript(sqlText) {
		return sqlText, strings.TrimSpace(sqlText) != ";"
	}
	stmts, err := SplitStatements(sqlText)
	if err != nil || len(stmts) > 1 {
		return sqlText, true
	}
	if len(stmts) == 0 {
		return "", false
	}
	toks, err := lex(sqlText)
	if err != nil {
		return sqlText, true
	}
	start, i := 0, 0
	for ; toks[i].kind == tkPunct && toks[i].text == ";"; i++ {
		start = toks[i].End
	}
	end := toks[i].Start + len(stmts[0])
	if rest := strings.TrimSpace(sqlText[end:]); strings.HasPrefix(rest, ";") {
		end = len(sqlText) - len(strings.TrimLeft(sqlText[end:], " \t\r\n\f\v")) + 1
	}
	return sqlText[start:end], true
}

// digitSeparator is '_': a numeric literal may carry it between digits.
const digitSeparator = '_'

// dequoteNumber removes every separator from a numeric literal and rejects one
// not between two digits. hex indicates an "0x" literal (neighbors tested with
// hex digit rules, not decimal digit rules).
func dequoteNumber(lit string, hex bool) (string, error) {
	if !strings.ContainsRune(lit, digitSeparator) {
		return lit, nil
	}
	isPart := func(b byte) bool { return b >= '0' && b <= '9' }
	if hex {
		isPart = func(b byte) bool { _, ok := hexDigit(b); return ok }
	}
	var b strings.Builder
	b.Grow(len(lit))
	for i := 0; i < len(lit); i++ {
		if lit[i] != digitSeparator {
			b.WriteByte(lit[i])
			continue
		}
		if i == 0 || i+1 >= len(lit) || !isPart(lit[i-1]) || !isPart(lit[i+1]) {
			return "", fmt.Errorf("engine: unrecognized token: %q", lit)
		}
	}
	return b.String(), nil
}
