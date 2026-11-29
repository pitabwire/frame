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
	return transactionControlKeywords(leadingKeywords(stmt))
}

// transactionControlKeywords reports whether a statement's two leading
// keywords (see leadingKeywords) make it transaction control.
func transactionControlKeywords(first, second string) bool {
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

// word is a token of a statement at a parenthesis depth. Literals and
// quoted identifiers are recorded as the placeholders "'" and `"`, so their
// contents never read as keywords.
type word struct {
	text  string
	depth int
}

// statementWords returns the tokens of stmt that are words, literals or
// quoted identifiers, upper-cased, with their parenthesis depth. Comments
// are skipped.
func statementWords(stmt string) []word {
	var out []word
	depth := 0
	for i := 0; i < len(stmt); {
		c := stmt[i]
		switch {
		case c == '(':
			depth++
			i++
		case c == ')':
			depth--
			i++
		case c == '\'':
			out = append(out, word{"'", depth})
			i = skipQuoted(stmt, i, '\'', false)
		case c == '"':
			out = append(out, word{`"`, depth})
			i = skipQuoted(stmt, i, '"', false)
		case c == '$':
			out = append(out, word{"'", depth})
			i = skipDollarQuoted(stmt, i)
		case c == '-' && i+1 < len(stmt) && stmt[i+1] == '-':
			i = skipLineComment(stmt, i)
		case c == '/' && i+1 < len(stmt) && stmt[i+1] == '*':
			i = skipBlockComment(stmt, i)
		case isIdentStart(c):
			j := i
			for j < len(stmt) && isIdentContByte(stmt[j]) {
				j++
			}
			if j-i == 1 && (c == 'E' || c == 'e') && j < len(stmt) && stmt[j] == '\'' {
				out = append(out, word{"'", depth})
				i = skipQuoted(stmt, j, '\'', true)
				continue
			}
			out = append(out, word{strings.ToUpper(stmt[i:j]), depth})
			i = j
		default:
			i++
		}
	}
	return out
}

// persistsSessionData reports statements that leave row data on the server
// session beyond the transaction: WITH HOLD cursors and temporary tables
// that keep their rows past COMMIT (CREATE TEMP TABLE, CREATE TEMP TABLE
// AS, SELECT INTO TEMP), also behind EXPLAIN or PREPARE. Behind a pooler
// another client can read them on the same backend, outside RLS. Temporary
// tables created ON COMMIT DROP or ON COMMIT DELETE ROWS keep no rows and
// are allowed. Statements inside function or DO bodies are not inspected.
func persistsSessionData(stmt string) bool {
	all := statementWords(stmt)
	if len(all) == 0 {
		return false
	}
	base := all[0].depth
	words := make([]string, 0, len(all))
	for _, w := range all {
		if w.depth == base {
			words = append(words, w.text)
		}
	}
	return wordsPersistSessionData(words)
}

func wordsPersistSessionData(words []string) bool {
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "EXPLAIN":
		i := 1
		for i < len(words) && (words[i] == "ANALYZE" || words[i] == "ANALYSE" || words[i] == "VERBOSE") {
			i++
		}
		return wordsPersistSessionData(words[i:])
	case "PREPARE":
		for i, w := range words {
			if w == "AS" {
				return wordsPersistSessionData(words[i+1:])
			}
		}
		return false
	case "DECLARE":
		for i := 1; i+1 < len(words) && words[i] != "FOR"; i++ {
			if words[i] == "WITH" && words[i+1] == "HOLD" {
				return true
			}
		}
		return false
	case "CREATE":
		return createsPersistentTempTable(words)
	case "SELECT", "WITH":
		return selectsIntoTemp(words)
	}
	return false
}

func isTempKeyword(w string) bool { return w == "TEMP" || w == "TEMPORARY" }

func createsPersistentTempTable(words []string) bool {
	i := 1
	if i+1 < len(words) && words[i] == "OR" && words[i+1] == "REPLACE" {
		i += 2
	}
	if i < len(words) && (words[i] == "GLOBAL" || words[i] == "LOCAL") {
		i++
	}
	if i+1 >= len(words) || !isTempKeyword(words[i]) || words[i+1] != "TABLE" {
		return false
	}
	rest := words[i+1:]
	for j := range rest {
		if rest[j] != "ON" || j+2 >= len(rest) || rest[j+1] != sqlCommit {
			continue
		}
		if action := rest[j+2]; action == "DROP" || action == "DELETE" {
			return false
		}
	}
	return true
}

func selectsIntoTemp(words []string) bool {
	for _, w := range words {
		switch w {
		case "INSERT", "UPDATE", "DELETE", "MERGE":
			return false // INTO belongs to the DML, not SELECT INTO
		}
	}
	for i := 0; i+1 < len(words); i++ {
		if words[i] != "INTO" {
			continue
		}
		next := words[i+1]
		if (next == "GLOBAL" || next == "LOCAL") && i+2 < len(words) {
			next = words[i+2]
		}
		if isTempKeyword(next) {
			return true
		}
	}
	return false
}
