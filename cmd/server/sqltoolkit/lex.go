package sqltoolkit

import (
	"strings"
	"unicode"
)

// lexMode describes how one SQL server tokenizes comments, string literals and
// quoted identifiers.
//
// The read-only gates (StrictReadOnly* / ForbiddenWrite) scan the text that is
// left after blanking comments and literals. That blanking has to follow the
// *server's* rules exactly: whenever the scanner and the server disagree about
// where a string or comment ends, text the server executes can hide inside
// what the scanner believes is a literal. Examples that a single MySQL-flavoured
// stripper got wrong:
//
//   - PostgreSQL (standard_conforming_strings=on, the default since 9.1):
//     '\' is a complete one-character string — a backslash does not escape the
//     closing quote. Treating it as an escape shifts every later string boundary.
//   - PostgreSQL: '#' is the XOR operator, not a comment; /* */ comments nest;
//     $tag$…$tag$ is a string constant.
//   - MySQL: '--' starts a comment only when followed by whitespace/control/end
//     ("1--1" is 1 - -1); "…" is a string with backslash escapes (unless
//     ANSI_QUOTES); /*!NNNNN …*/ bodies are executed or discarded by version.
type lexMode struct {
	backslashSingle   bool // '…' treats \ as an escape (MySQL default; PostgreSQL with standard_conforming_strings=off)
	doubleIsString    bool // "…" is a string literal (MySQL without ANSI_QUOTES); otherwise a quoted identifier
	backslashDouble   bool // a "…" string treats \ as an escape (MySQL default)
	backtickIdent     bool // `…` quotes an identifier (MySQL)
	hashComment       bool // # starts a line comment (MySQL)
	dashNeedsSpace    bool // -- is a comment only before whitespace/control/end (MySQL); PostgreSQL: always
	versionedComments bool // /*!…*/ and /*M!…*/ bodies may be executed (MySQL / MariaDB)
	hintComments      bool // /*+…*/ optimizer hints are scanned by a separate hint lexer (MySQL 8)
	nestedBlock       bool // /* … /* … */ … */ nests (PostgreSQL)
	dollarQuote       bool // $tag$…$tag$ string constants (PostgreSQL)
	eStrings          bool // E'…' escape-string constants (PostgreSQL)
	unicodeIdent      bool // flag U&"…" identifiers, whose escapes can spell any name (PostgreSQL)
}

var (
	// legacyLex reproduces the historical StripCommentsAndStrings rules used by the
	// audit / optimize / row-limit heuristics. It is not tied to one engine.
	legacyLex = lexMode{backslashSingle: true, backtickIdent: true, hashComment: true, versionedComments: true}

	// mysqlDefaultLex follows MySQL / MariaDB with the default sql_mode.
	mysqlDefaultLex = lexMode{
		backslashSingle: true, doubleIsString: true, backslashDouble: true, backtickIdent: true,
		hashComment: true, dashNeedsSpace: true, versionedComments: true, hintComments: true,
	}

	// pgStandardLex follows PostgreSQL with standard_conforming_strings=on (default).
	pgStandardLex = lexMode{nestedBlock: true, dollarQuote: true, eStrings: true, unicodeIdent: true}
	// pgLegacyLex follows PostgreSQL with standard_conforming_strings=off, where
	// ordinary '…' strings also process backslash escapes.
	pgLegacyLex = lexMode{backslashSingle: true, nestedBlock: true, dollarQuote: true, eStrings: true, unicodeIdent: true}
)

// mysqlLexForSQLMode returns the MySQL lexical rules selected by an sql_mode
// value (as returned by SELECT @@SESSION.sql_mode).
func mysqlLexForSQLMode(sqlMode string) lexMode {
	m := mysqlDefaultLex
	for _, f := range strings.Split(strings.ToUpper(sqlMode), ",") {
		switch strings.TrimSpace(f) {
		case "NO_BACKSLASH_ESCAPES":
			m.backslashSingle = false
			m.backslashDouble = false
		case "ANSI_QUOTES", "ANSI", "ORACLE", "POSTGRESQL", "MSSQL", "DB2", "MAXDB":
			// Combination modes that include ANSI_QUOTES ("…" quotes identifiers).
			m.doubleIsString = false
		}
	}
	return m
}

// lexOut is the result of blanking comments and literals under one lexMode.
type lexOut struct {
	// code keeps the characters the server parses as code. Comments and string
	// literals become spaces (block-comment newlines are kept); quoted
	// identifiers become 'x' so word scans still see a token there.
	code string
	// calls is code with quoted identifiers spelled out (lower-cased), for
	// function-name scans: PostgreSQL resolves "pg_sleep"(5) to pg_sleep.
	calls string
	// ambiguous reports a construct whose end the server may place somewhere
	// else (an executable / hint comment whose body holds quotes or comments,
	// or that is never closed). The gates reject such statements outright.
	ambiguous bool
	// unicodeIdent reports a PostgreSQL U&"…" identifier.
	unicodeIdent bool
}

func lexSQL(sql string, m lexMode) lexOut {
	lx := &lexer{src: []rune(sql), m: m}
	lx.code.Grow(len(sql))
	lx.calls.Grow(len(sql))
	lx.run(0, len(lx.src), true)
	return lexOut{code: lx.code.String(), calls: lx.calls.String(), ambiguous: lx.ambiguous, unicodeIdent: lx.unicodeIdent}
}

type lexer struct {
	src                     []rune
	m                       lexMode
	code, calls             strings.Builder
	ambiguous, unicodeIdent bool
}

func (lx *lexer) emit(r rune) {
	lx.code.WriteRune(r)
	lx.calls.WriteRune(r)
}

// blank writes one space per rune of src[from:to].
func (lx *lexer) blank(from, to int) {
	for k := from; k < to; k++ {
		lx.code.WriteByte(' ')
		lx.calls.WriteByte(' ')
	}
}

// blankBlock is blank but keeps newlines (block comments span lines).
func (lx *lexer) blankBlock(from, to int) {
	for k := from; k < to; k++ {
		if lx.src[k] == '\n' {
			lx.code.WriteByte('\n')
			lx.calls.WriteByte('\n')
		} else {
			lx.code.WriteByte(' ')
			lx.calls.WriteByte(' ')
		}
	}
}

func (lx *lexer) ident(from, to int) {
	for k := from; k < to; k++ {
		lx.code.WriteByte('x')
		lx.calls.WriteRune(unicode.ToLower(lx.src[k]))
	}
}

func (lx *lexer) hasPrefixAt(i int, p string) bool {
	k := i
	for _, r := range p {
		if k >= len(lx.src) || lx.src[k] != r {
			return false
		}
		k++
	}
	return true
}

// isWordRune reports runes that continue an identifier / keyword / number token.
func isWordRune(r rune) bool {
	return r == '_' || r == '$' || r >= 0x80 ||
		(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// startsToken reports whether position i begins a new token (it is not glued to
// a preceding identifier / number).
func (lx *lexer) startsToken(i int) bool {
	return i == 0 || !isWordRune(lx.src[i-1])
}

// mysqlDashComment reports whether "--" at i starts a MySQL comment: the second
// dash must be followed by whitespace, a control character or end of input.
// (MySQL's own check is ASCII-only, so no Unicode spaces here.)
func (lx *lexer) mysqlDashComment(i int) bool {
	if i+2 >= len(lx.src) {
		return true
	}
	c := lx.src[i+2]
	return c <= ' ' || c == 0x7f
}

// closeComment returns the index of the first "*/" in src[from:to], or -1.
func (lx *lexer) closeComment(from, to int) int {
	for k := from; k+1 < to; k++ {
		if lx.src[k] == '*' && lx.src[k+1] == '/' {
			return k
		}
	}
	return -1
}

// run lexes src[start:end] and reports whether it ended outside any literal or
// comment. top marks the outermost call; nested calls lex the body of an
// executable comment, where a line comment or literal that reaches the end
// would swallow the closing "*/".
func (lx *lexer) run(start, end int, top bool) bool {
	s, m := lx.src, lx.m
	for i := start; i < end; {
		r := s[i]

		// Line comments: -- and (MySQL) #.
		if (r == '-' && i+1 < end && s[i+1] == '-' && (!m.dashNeedsSpace || lx.mysqlDashComment(i))) ||
			(r == '#' && m.hashComment) {
			j := i
			for j < end && s[j] != '\n' {
				j++
			}
			lx.blank(i, j)
			if j >= end && !top {
				return false
			}
			i = j
			continue
		}

		if r == '/' && i+1 < end && s[i+1] == '*' {
			// MySQL / MariaDB executable comment: /*!…*/, /*!NNNNN …*/, /*M!NNNNNN …*/.
			// Depending on the version the server either runs the body as SQL or
			// discards it as a comment. Both readings must end at the same "*/",
			// so the body has to lex cleanly up to the first raw "*/"; otherwise
			// (a quote, a nested comment, a line comment eating the "*/") the
			// statement is ambiguous.
			if m.versionedComments && top && (lx.hasPrefixAt(i, "/*!") || lx.hasPrefixAt(i, "/*M!")) {
				j := i + 3
				if s[i+2] == 'M' {
					j = i + 4
				}
				for j < end && s[j] >= '0' && s[j] <= '9' {
					j++
				}
				k := lx.closeComment(j, end)
				if k < 0 {
					lx.ambiguous = true
					lx.blankBlock(i, end)
					return true
				}
				sub := &lexer{src: s, m: m}
				if sub.run(j, k, false) {
					lx.blankBlock(i, j)
					lx.code.WriteString(sub.code.String())
					lx.calls.WriteString(sub.calls.String())
					lx.unicodeIdent = lx.unicodeIdent || sub.unicodeIdent
					lx.ambiguous = lx.ambiguous || sub.ambiguous
					lx.blankBlock(k, k+2)
				} else {
					lx.ambiguous = true
					lx.blankBlock(i, k+2)
				}
				i = k + 2
				continue
			}
			// MySQL 8 optimizer hints are tokenized by a separate scanner that
			// understands quoted names, so a quote left open before the first raw
			// "*/" (BKA(`*/`)) moves the end. Quotes closed inside are fine.
			if m.hintComments && lx.hasPrefixAt(i, "/*+") {
				k := lx.closeComment(i+3, end)
				if k < 0 {
					lx.ambiguous = true
					lx.blankBlock(i, end)
					return top
				}
				sub := &lexer{src: s, m: m}
				if !sub.run(i+3, k, false) || sub.ambiguous {
					lx.ambiguous = true
				}
				lx.blankBlock(i, k+2)
				i = k + 2
				continue
			}
			// Ordinary block comment (nesting in PostgreSQL).
			depth, j := 1, i+2
			for j < end && depth > 0 {
				if m.nestedBlock && s[j] == '/' && j+1 < end && s[j+1] == '*' {
					depth++
					j += 2
					continue
				}
				if s[j] == '*' && j+1 < end && s[j+1] == '/' {
					depth--
					j += 2
					continue
				}
				j++
			}
			lx.blankBlock(i, j)
			if depth > 0 && !top {
				return false
			}
			i = j
			continue
		}

		// String literals.
		if r == '\'' || (r == '"' && m.doubleIsString) {
			backslash := m.backslashSingle
			if r == '"' {
				backslash = m.backslashDouble
			} else if m.eStrings && i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') && lx.startsToken(i-1) {
				backslash = true // PostgreSQL E'…'
			}
			j, closed := i+1, false
			for j < end {
				c := s[j]
				if backslash && c == '\\' && j+1 < end {
					j += 2
					continue
				}
				if c == r {
					if j+1 < end && s[j+1] == r { // doubled quote
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				j++
			}
			lx.blank(i, j)
			if !closed && !top {
				return false
			}
			i = j
			continue
		}

		// Quoted identifiers: "…" (unless a string) and, for MySQL, `…`.
		if r == '"' || (r == '`' && m.backtickIdent) {
			if r == '"' && m.unicodeIdent && i >= 2 && s[i-1] == '&' && (s[i-2] == 'u' || s[i-2] == 'U') && lx.startsToken(i-2) {
				lx.unicodeIdent = true
			}
			j, closed := i+1, false
			for j < end {
				if s[j] == r {
					if j+1 < end && s[j+1] == r { // doubled quote
						j += 2
						continue
					}
					closed = true
					break
				}
				j++
			}
			lx.blank(i, i+1)
			lx.ident(i+1, j)
			if closed {
				lx.blank(j, j+1)
				j++
			} else if !top {
				return false
			}
			i = j
			continue
		}

		// PostgreSQL dollar-quoted string: $$…$$ or $tag$…$tag$. A '$' glued to a
		// preceding identifier is part of that identifier (foo$bar); "$1" is a
		// parameter. (When '$' follows a number or another constant PostgreSQL
		// would also open a dollar quote, but constant-next-to-constant is a
		// syntax error, so nothing runs in that case.)
		if r == '$' && m.dollarQuote && lx.startsToken(i) {
			j := i + 1
			if j < end && isDollarTagStart(s[j]) {
				for j < end && (isDollarTagStart(s[j]) || (s[j] >= '0' && s[j] <= '9')) {
					j++
				}
			}
			if j < end && s[j] == '$' {
				if k := indexRunes(s, j+1, end, s[i:j+1]); k >= 0 {
					stop := k + (j + 1 - i)
					lx.blank(i, stop)
					i = stop
					continue
				}
				lx.blank(i, end)
				if !top {
					return false
				}
				i = end
				continue
			}
		}

		lx.emit(r)
		i++
	}
	return true
}

// isDollarTagStart reports runes allowed to start a PostgreSQL dollar-quote tag
// (digits may follow, but not lead).
func isDollarTagStart(r rune) bool {
	return r == '_' || r >= 0x80 || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// indexRunes returns the index of the first occurrence of pat in s[from:to], or -1.
func indexRunes(s []rune, from, to int, pat []rune) int {
	for k := from; k+len(pat) <= to; k++ {
		match := true
		for p := range pat {
			if s[k+p] != pat[p] {
				match = false
				break
			}
		}
		if match {
			return k
		}
	}
	return -1
}

// firstWord returns the lower-cased first whitespace-separated word of s.
func firstWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return strings.ToLower(f[0])
}
