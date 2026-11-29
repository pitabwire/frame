package postgres

import (
	"strings"
	"unicode"
)

// splitStatements splits a simple-query string into its statements on
// top-level semicolons. It understands single-quoted strings (” escapes),
// E” strings (backslash escapes), double-quoted identifiers, dollar-quoted
// strings ($$ and $tag$), line comments and nested block comments, so a ';'
// inside any of them does not split. Empty statements are dropped.
func splitStatements(sql string) []string {
	var out []string
	start := 0
	for i := 0; i < len(sql); {
		switch c := sql[i]; {
		case c == '\'':
			i = skipQuoted(sql, i, '\'', false)
		case isIdentStart(c):
			i = skipIdentifier(sql, i)
		case c == '"':
			i = skipQuoted(sql, i, '"', false)
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i = skipLineComment(sql, i)
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i = skipBlockComment(sql, i)
		case c == '$':
			i = skipDollarQuoted(sql, i)
		case c == ';':
			if stmt := strings.TrimSpace(sql[start:i]); !isEmptyStatement(stmt) {
				out = append(out, stmt)
			}
			i++
			start = i
		default:
			i++
		}
	}
	if stmt := strings.TrimSpace(sql[start:]); !isEmptyStatement(stmt) {
		out = append(out, stmt)
	}
	return out
}

// skipIdentifier returns the index after the identifier or keyword token
// starting at i. A lone E/e directly followed by a quote starts an E”
// string, which is skipped with it.
func skipIdentifier(sql string, i int) int {
	j := i
	for j < len(sql) && isIdentContByte(sql[j]) {
		j++
	}
	if j-i == 1 && (sql[i] == 'E' || sql[i] == 'e') && j < len(sql) && sql[j] == '\'' {
		j = skipQuoted(sql, j, '\'', true)
	}
	return j
}

// skipLineComment returns the index after the -- comment starting at i.
// Postgres ends it at either \n or \r.
func skipLineComment(sql string, i int) int {
	if nl := strings.IndexAny(sql[i:], "\r\n"); nl >= 0 {
		return i + nl + 1
	}
	return len(sql)
}

// isEmptyStatement reports a fragment holding only whitespace and comments,
// which Postgres does not execute as a statement.
func isEmptyStatement(stmt string) bool {
	for i := 0; i < len(stmt); {
		switch {
		case unicode.IsSpace(rune(stmt[i])):
			i++
		case strings.HasPrefix(stmt[i:], "--"):
			i = skipLineComment(stmt, i)
		case strings.HasPrefix(stmt[i:], "/*"):
			i = skipBlockComment(stmt, i)
		default:
			return false
		}
	}
	return true
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// isIdentContByte: Postgres identifiers may also contain '$'.
func isIdentContByte(b byte) bool { return isIdentByte(b) || b == '$' }

// skipQuoted returns the index just past the quoted run starting at i.
func skipQuoted(sql string, i int, quote byte, backslash bool) int {
	for j := i + 1; j < len(sql); j++ {
		switch sql[j] {
		case '\\':
			if backslash {
				j++
			}
		case quote:
			if j+1 < len(sql) && sql[j+1] == quote {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(sql)
}

func skipBlockComment(sql string, i int) int {
	depth := 0
	for j := i; j+1 < len(sql); j++ {
		switch {
		case sql[j] == '/' && sql[j+1] == '*':
			depth++
			j++
		case sql[j] == '*' && sql[j+1] == '/':
			depth--
			j++
			if depth == 0 {
				return j + 1
			}
		}
	}
	return len(sql)
}

// skipDollarQuoted skips $tag$...$tag$ starting at i; a '$' that does not
// open a dollar quote (e.g. a $1 placeholder) is skipped alone.
func skipDollarQuoted(sql string, i int) int {
	end := i + 1
	for end < len(sql) && (isIdentByte(sql[end]) && (sql[end] < '0' || sql[end] > '9' || end != i+1)) {
		end++
	}
	if end >= len(sql) || sql[end] != '$' {
		return i + 1
	}
	tag := sql[i : end+1]
	if closeAt := strings.Index(sql[end+1:], tag); closeAt >= 0 {
		return end + 1 + closeAt + len(tag)
	}
	return len(sql)
}

// leadingKeywords returns the first two keywords of stmt, upper-cased,
// skipping leading comments and whitespace.
func leadingKeywords(stmt string) (string, string) {
	const keywords = 2
	words := make([]string, 0, keywords)
	for i := 0; i < len(stmt) && len(words) < keywords; {
		switch {
		case unicode.IsSpace(rune(stmt[i])) || stmt[i] == '(':
			i++
		case strings.HasPrefix(stmt[i:], "--"):
			if nl := strings.IndexAny(stmt[i:], "\r\n"); nl >= 0 {
				i += nl + 1
			} else {
				i = len(stmt)
			}
		case strings.HasPrefix(stmt[i:], "/*"):
			i = skipBlockComment(stmt, i)
		case isIdentByte(stmt[i]):
			j := i
			for j < len(stmt) && isIdentByte(stmt[j]) {
				j++
			}
			words = append(words, strings.ToUpper(stmt[i:j]))
			i = j
		default:
			return wordAt(words, 0), wordAt(words, 1)
		}
	}
	return wordAt(words, 0), wordAt(words, 1)
}

func wordAt(words []string, i int) string {
	if i < len(words) {
		return words[i]
	}
	return ""
}

// isProcedureCall reports CALL and DO, whose bodies may contain
// transaction control (COMMIT/ROLLBACK in a procedure or DO block).
func isProcedureCall(stmt string) bool {
	first, _ := leadingKeywords(stmt)
	return first == "CALL" || first == "DO"
}

// isTransactionControl reports statements that begin, end or split a
// transaction. SET TRANSACTION / SET SESSION CHARACTERISTICS only change
// characteristics of the current or later transactions and are not
// transaction control.
func isTransactionControl(stmt string) bool {
	first, second := leadingKeywords(stmt)
	switch first {
	case "BEGIN", "START", sqlCommit, "END", sqlRollback, "ABORT", "SAVEPOINT", "RELEASE":
		return true
	case "PREPARE":
		return second == "TRANSACTION"
	}
	return false
}

func isIdentStart(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}
