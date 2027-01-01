// Package sqllex provides a lightweight PostgreSQL lexical scanner.
// It handles line comments, nested block comments, standard and E'' strings,
// double-quoted identifiers, dollar-quoted strings, $N parameters, and
// 1-based statement line ranges.
package sqllex

import (
	"strings"
)

type TokenKind int

const (
	TokIdent TokenKind = iota
	TokQuotedIdent
	TokString
	TokNumber
	TokLParen
	TokRParen
	TokComma
	TokSemi
	TokDot
	TokParam
	TokOther
)

type Token struct {
	Kind  TokenKind
	Raw   string
	Lower string
	Start int
	End   int
}

type Statement struct {
	Tokens    []Token
	SQL       string
	Start     int
	End       int
	StartLine int
	EndLine   int
}

// Lex tokenizes a PostgreSQL SQL string, skipping whitespace and comments.
func Lex(sql string) []Token {
	var toks []Token
	n := len(sql)
	i := 0

	for i < n {
		c := sql[i]

		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		// Line comment: -- ...\n
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}

		// Nested block comment: /* /* ... */ */
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}

		// Escape string literal: E'...' or e'...'
		if (c == 'E' || c == 'e') && i+1 < n && sql[i+1] == '\'' {
			start := i
			i = scanEscapeString(sql, i+2)
			raw := sql[start:i]
			toks = append(toks, Token{Kind: TokString, Raw: raw, Lower: strings.ToLower(raw), Start: start, End: i})
			continue
		}

		// Standard single-quoted string: '...'
		if c == '\'' {
			start := i
			i = scanStdString(sql, i+1)
			raw := sql[start:i]
			toks = append(toks, Token{Kind: TokString, Raw: raw, Lower: strings.ToLower(raw), Start: start, End: i})
			continue
		}

		// Double-quoted identifier: "..."
		if c == '"' {
			start := i
			end, unesc := scanQuotedIdent(sql, i+1)
			toks = append(toks, Token{Kind: TokQuotedIdent, Raw: sql[start:end], Lower: strings.ToLower(unesc), Start: start, End: end})
			i = end
			continue
		}

		// Dollar-quoted string ($tag$...$tag$) or positional parameter ($1)
		if c == '$' {
			if end, ok := matchDollarQuote(sql, i); ok {
				raw := sql[i:end]
				toks = append(toks, Token{Kind: TokString, Raw: raw, Lower: raw, Start: i, End: end})
				i = end
				continue
			}
			if i+1 < n && isDigit(sql[i+1]) {
				start := i
				i++
				for i < n && isDigit(sql[i]) {
					i++
				}
				raw := sql[start:i]
				toks = append(toks, Token{Kind: TokParam, Raw: raw, Lower: raw, Start: start, End: i})
				continue
			}
			toks = append(toks, Token{Kind: TokOther, Raw: "$", Lower: "$", Start: i, End: i + 1})
			i++
			continue
		}

		switch c {
		case '(':
			toks = append(toks, Token{Kind: TokLParen, Raw: "(", Lower: "(", Start: i, End: i + 1})
			i++
			continue
		case ')':
			toks = append(toks, Token{Kind: TokRParen, Raw: ")", Lower: ")", Start: i, End: i + 1})
			i++
			continue
		case ',':
			toks = append(toks, Token{Kind: TokComma, Raw: ",", Lower: ",", Start: i, End: i + 1})
			i++
			continue
		case ';':
			toks = append(toks, Token{Kind: TokSemi, Raw: ";", Lower: ";", Start: i, End: i + 1})
			i++
			continue
		case '.':
			toks = append(toks, Token{Kind: TokDot, Raw: ".", Lower: ".", Start: i, End: i + 1})
			i++
			continue
		}

		if isDigit(c) {
			start := i
			i++
			hasDot := false
			for i < n {
				if isDigit(sql[i]) {
					i++
					continue
				}
				if sql[i] == '.' && !hasDot && i+1 < n && isDigit(sql[i+1]) {
					hasDot = true
					i++
					continue
				}
				break
			}
			raw := sql[start:i]
			toks = append(toks, Token{Kind: TokNumber, Raw: raw, Lower: raw, Start: start, End: i})
			continue
		}

		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentCont(sql[i]) {
				i++
			}
			raw := sql[start:i]
			toks = append(toks, Token{Kind: TokIdent, Raw: raw, Lower: strings.ToLower(raw), Start: start, End: i})
			continue
		}

		toks = append(toks, Token{Kind: TokOther, Raw: sql[i : i+1], Lower: sql[i : i+1], Start: i, End: i + 1})
		i++
	}

	return toks
}

// SplitStatements splits SQL on top-level semicolons outside strings and comments,
// computing 1-based StartLine and EndLine for each non-empty statement.
func SplitStatements(sql string) []Statement {
	toks := Lex(sql)
	var stmts []Statement
	var cur []Token

	flush := func() {
		if len(cur) == 0 {
			return
		}
		start := cur[0].Start
		end := cur[len(cur)-1].End
		stmts = append(stmts, Statement{
			Tokens:    cur,
			SQL:       strings.TrimSpace(sql[start:end]),
			Start:     start,
			End:       end,
			StartLine: lineAt(sql, start),
			EndLine:   lineAt(sql, end),
		})
		cur = nil
	}

	for _, tok := range toks {
		if tok.Kind == TokSemi {
			flush()
			continue
		}
		cur = append(cur, tok)
	}
	flush()
	return stmts
}

func lineAt(s string, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(s) {
		offset = len(s)
	}
	return 1 + strings.Count(s[:offset], "\n")
}

// TxControl returns "begin", "commit", "rollback", or "" for transaction-boundary statements.
// ROLLBACK TO SAVEPOINT is not treated as ending the transaction.
func TxControl(stmt Statement) string {
	t := stmt.Tokens
	if len(t) == 0 || t[0].Kind != TokIdent {
		return ""
	}
	switch t[0].Lower {
	case "begin":
		return "begin"
	case "start":
		if len(t) >= 2 && t[1].Kind == TokIdent && t[1].Lower == "transaction" {
			return "begin"
		}
	case "commit", "end":
		return "commit"
	case "rollback":
		if len(t) >= 2 && t[1].Kind == TokIdent && t[1].Lower == "to" {
			return ""
		}
		return "rollback"
	}
	return ""
}

// MustRunOutsideTx reports whether stmt cannot execute inside an explicit PostgreSQL transaction block.
func MustRunOutsideTx(stmt Statement) bool {
	t := stmt.Tokens
	if len(t) == 0 || t[0].Kind != TokIdent {
		return false
	}
	k0 := t[0].Lower
	if k0 == "vacuum" {
		return true
	}
	if hasIdent(t, "concurrently") && (k0 == "create" || k0 == "drop" || k0 == "reindex") {
		return true
	}
	if len(t) >= 2 && t[1].Kind == TokIdent {
		k1 := t[1].Lower
		if (k0 == "create" || k0 == "drop") && k1 == "database" {
			return true
		}
		if k0 == "alter" && k1 == "system" {
			return true
		}
		if k0 == "alter" && k1 == "type" && hasSequence(t, "add", "value") {
			return true
		}
	}
	return false
}

// IsNoopControl reports whether stmt is a session/transaction control statement
// rather than DDL or DML touching table data.
func IsNoopControl(stmt Statement) bool {
	t := stmt.Tokens
	if len(t) == 0 || t[0].Kind != TokIdent {
		return false
	}
	switch t[0].Lower {
	case "set", "reset", "show", "begin", "commit", "end", "rollback", "savepoint", "release":
		return true
	case "start":
		return len(t) >= 2 && t[1].Kind == TokIdent && t[1].Lower == "transaction"
	}
	return false
}

func hasIdent(toks []Token, kw string) bool {
	for _, tok := range toks {
		if tok.Kind == TokIdent && tok.Lower == kw {
			return true
		}
	}
	return false
}

func hasSequence(toks []Token, a, b string) bool {
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].Kind == TokIdent && toks[i].Lower == a &&
			toks[i+1].Kind == TokIdent && toks[i+1].Lower == b {
			return true
		}
	}
	return false
}

// RedactLiterals replaces string literal contents (including E'' and dollar-quoted
// strings) with '?' while preserving SQL structure and comments.
func RedactLiterals(sql string) string {
	toks := Lex(sql)
	if len(toks) == 0 {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql))
	pos := 0
	replaced := false
	for _, tok := range toks {
		if tok.Kind != TokString {
			continue
		}
		b.WriteString(sql[pos:tok.Start])
		b.WriteString("'?'")
		pos = tok.End
		replaced = true
	}
	if !replaced {
		return sql
	}
	b.WriteString(sql[pos:])
	return b.String()
}

func scanStdString(sql string, i int) int {
	n := len(sql)
	for i < n {
		if sql[i] == '\'' {
			if i+1 < n && sql[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

func scanEscapeString(sql string, i int) int {
	n := len(sql)
	for i < n {
		if sql[i] == '\\' {
			if i+1 < n {
				i += 2
				continue
			}
			return n
		}
		if sql[i] == '\'' {
			if i+1 < n && sql[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

func scanQuotedIdent(sql string, i int) (int, string) {
	n := len(sql)
	var b strings.Builder
	for i < n {
		if sql[i] == '"' {
			if i+1 < n && sql[i+1] == '"' {
				b.WriteByte('"')
				i += 2
				continue
			}
			return i + 1, b.String()
		}
		b.WriteByte(sql[i])
		i++
	}
	return n, b.String()
}

func matchDollarQuote(sql string, start int) (int, bool) {
	n := len(sql)
	i := start + 1
	if i >= n {
		return 0, false
	}
	if sql[i] == '$' {
		i++
	} else if isTagStart(sql[i]) {
		i++
		for i < n && isTagCont(sql[i]) {
			i++
		}
		if i >= n || sql[i] != '$' {
			return 0, false
		}
		i++
	} else {
		return 0, false
	}

	tag := sql[start:i]
	closeIdx := strings.Index(sql[i:], tag)
	if closeIdx < 0 {
		return n, true
	}
	return i + closeIdx + len(tag), true
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || isDigit(c) || c == '$'
}

func isTagStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isTagCont(c byte) bool {
	return isTagStart(c) || isDigit(c)
}
