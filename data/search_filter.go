package data

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// ErrInvalidSearchFilter is returned (wrapped) when a search filter key, a structured
// Filter or an OrderBy expression does not match the accepted grammar or names a
// column that is not allowed.
var ErrInvalidSearchFilter = errors.New("invalid search filter")

// Operator is a comparison accepted in a search filter.
type Operator string

// Operators accepted in filter keys and structured filters. Nothing else is accepted.
const (
	OpEq          Operator = "="
	OpNotEq       Operator = "<>"
	OpLt          Operator = "<"
	OpLte         Operator = "<="
	OpGt          Operator = ">"
	OpGte         Operator = ">="
	OpLike        Operator = "LIKE"
	OpILike       Operator = "ILIKE"
	OpNotLike     Operator = "NOT LIKE"
	OpNotILike    Operator = "NOT ILIKE"
	OpIn          Operator = "IN"
	OpNotIn       Operator = "NOT IN"
	OpIsNull      Operator = "IS NULL"
	OpIsNotNull   Operator = "IS NOT NULL"
	OpContains    Operator = "@>" // jsonb / array containment
	OpContainedBy Operator = "<@"

	// Full-text search: <column> @@ <fn>([config,] ?).
	OpWebSearch    Operator = "@@ websearch_to_tsquery"
	OpPlainSearch  Operator = "@@ plainto_tsquery"
	OpPhraseSearch Operator = "@@ phraseto_tsquery"
	OpTSQuery      Operator = "@@ to_tsquery"
)

const (
	maxFilterKeyLen   = 256
	maxIdentifierLen  = 63 // Postgres NAMEDATALEN-1
	maxJSONPathKeyLen = 128
	maxJSONPathDepth  = 8
	maxOrderByItems   = 8
)

func isTSFunction(name string) bool {
	switch name {
	case "websearch_to_tsquery", "plainto_tsquery", "phraseto_tsquery", "to_tsquery":
		return true
	}
	return false
}

// Filter is a structured search predicate: Column Operator Value.
//
// Column is an allowed column, an allowed qualified column ("table.column") or a jsonb
// path rooted at an allowed column ("properties ->> 'key'", "properties -> 'a' ->> 'b'").
// Operator must be one of the Op* constants. Value is bound as a query parameter;
// it is ignored for OpIsNull/OpIsNotNull. TextSearchConfig optionally names the
// regconfig for the full-text operators (e.g. "english").
type Filter struct {
	Column           string
	Operator         Operator
	Value            any
	TextSearchConfig string
}

// CompiledFilter is a validated, canonical SQL predicate and its bound arguments.
type CompiledFilter struct {
	SQL  string
	Args []any
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSearchFilter, fmt.Sprintf(format, args...))
}

// Compile validates f and renders it as a canonical predicate.
func (f Filter) Compile(validateColumn func(string) error) (CompiledFilter, error) {
	lhs, err := parseColumnExpr(f.Column, validateColumn)
	if err != nil {
		return CompiledFilter{}, err
	}
	norm := strings.Join(strings.Fields(string(f.Operator)), " ")
	if strings.HasPrefix(norm, "@@") {
		norm = strings.ToLower(norm)
	} else {
		norm = strings.ToUpper(norm)
	}
	op := Operator(norm)
	switch op {
	case OpEq, OpNotEq, OpLt, OpLte, OpGt, OpGte, OpLike, OpILike, OpNotLike, OpNotILike,
		OpIn, OpNotIn, OpContains, OpContainedBy:
		return CompiledFilter{SQL: lhs + " " + string(op) + " ?", Args: []any{f.Value}}, nil
	case "!=":
		return CompiledFilter{SQL: lhs + " <> ?", Args: []any{f.Value}}, nil
	case OpIsNull, OpIsNotNull:
		return CompiledFilter{SQL: lhs + " " + string(op)}, nil
	case OpWebSearch, OpPlainSearch, OpPhraseSearch, OpTSQuery:
		fn := strings.TrimSpace(strings.TrimPrefix(string(op), "@@"))
		return compileTextSearch(lhs, fn, f.TextSearchConfig, f.Value)
	}
	return CompiledFilter{}, invalid("operator %q is not allowed", f.Operator)
}

func compileTextSearch(lhs, fn, config string, value any) (CompiledFilter, error) {
	if config == "" {
		return CompiledFilter{SQL: fmt.Sprintf("%s @@ %s(?)", lhs, fn), Args: []any{value}}, nil
	}
	if !isRegConfig(config) {
		return CompiledFilter{}, invalid("text search config %q is not allowed", config)
	}
	return CompiledFilter{
		SQL:  fmt.Sprintf("%s @@ %s('%s', ?)", lhs, fn, strings.ToLower(config)),
		Args: []any{value},
	}, nil
}

// CompileFilter validates a string filter key (as used in SearchQuery.FiltersAndByValue
// and FiltersOrByValue) and renders it as a canonical predicate. The accepted grammar is
// exactly one predicate:
//
//	key   := lhs [ op "?" | "IN" ["("] "?" [")"] | "IS" ["NOT"] "NULL" | "@@" tsfn "(" [ "'" regconfig "'" "," ] "?" ")" ]
//	lhs   := column | table "." column | column ( ("->" | "->>") "'" jsonkey "'" )+
//	op    := = | <> | != | < | <= | > | >= | [NOT] LIKE | [NOT] ILIKE | NOT IN | @> | <@
//
// A bare lhs means "lhs = ?". The root column is checked with validateColumn. Keywords
// are case-insensitive; comments, semicolons, quotes (other than around a jsonb key or
// regconfig), sub-queries, literals, casts, functions other than the tsquery family and
// additional AND/OR terms are all rejected. Keys must never be trusted to carry SQL:
// use WithSearchClauses for code-constant compound predicates.
func CompileFilter(key string, value any, validateColumn func(string) error) (CompiledFilter, error) {
	if len(key) > maxFilterKeyLen {
		return CompiledFilter{}, invalid("filter key too long")
	}
	toks, err := tokenize(key)
	if err != nil {
		return CompiledFilter{}, err
	}
	p := &tokParser{toks: toks}
	lhsToks := p.takeColumnExpr()
	if len(lhsToks) == 0 {
		return CompiledFilter{}, invalid("filter key %q has no column", key)
	}
	lhs, err := renderColumnExpr(lhsToks, validateColumn)
	if err != nil {
		return CompiledFilter{}, err
	}

	if p.done() {
		return CompiledFilter{SQL: lhs + " = ?", Args: []any{value}}, nil
	}

	compiled, err := p.parsePredicate(lhs, value)
	if err != nil {
		return CompiledFilter{}, fmt.Errorf("%w (key %q)", err, key)
	}
	if !p.done() {
		return CompiledFilter{}, invalid("unexpected trailing tokens in filter key %q", key)
	}
	return compiled, nil
}

// CompileOrderBy validates an ORDER BY list: comma-separated items of
// column | table.column, each optionally followed by ASC|DESC and NULLS FIRST|LAST.
// The result is canonical (keywords upper-cased, single spaces).
func CompileOrderBy(orderBy string, validateColumn func(string) error) (string, error) {
	if len(orderBy) > maxFilterKeyLen {
		return "", invalid("order by too long")
	}
	items := strings.Split(orderBy, ",")
	if len(items) > maxOrderByItems {
		return "", invalid("too many order by items")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		compiled, err := compileOrderByItem(item, validateColumn)
		if err != nil {
			return "", err
		}
		out = append(out, compiled)
	}
	return strings.Join(out, ", "), nil
}

func compileOrderByItem(item string, validateColumn func(string) error) (string, error) {
	toks, err := tokenize(item)
	if err != nil {
		return "", err
	}
	p := &tokParser{toks: toks}
	colToks := p.takeQualifiedIdent()
	if colToks == nil {
		return "", invalid("order by item %q is not a column", item)
	}
	col, err := renderColumnExpr(colToks, validateColumn)
	if err != nil {
		return "", err
	}
	parts := []string{col}
	if p.acceptWord("ASC") {
		parts = append(parts, "ASC")
	} else if p.acceptWord("DESC") {
		parts = append(parts, "DESC")
	}
	if p.acceptWord("NULLS") {
		switch {
		case p.acceptWord("FIRST"):
			parts = append(parts, "NULLS FIRST")
		case p.acceptWord("LAST"):
			parts = append(parts, "NULLS LAST")
		default:
			return "", invalid("order by item %q: NULLS must be followed by FIRST or LAST", item)
		}
	}
	if !p.done() {
		return "", invalid("order by item %q has unexpected tokens", item)
	}
	return strings.Join(parts, " "), nil
}

// ValidateIdentifier reports whether s is a plain or table-qualified SQL identifier
// ([A-Za-z_][A-Za-z0-9_]*, optionally "table.column"), with no other characters.
func ValidateIdentifier(s string) error {
	parts := strings.Split(s, ".")
	if len(parts) > 2 { //nolint:mnd // table.column at most
		return invalid("identifier %q has too many parts", s)
	}
	for _, part := range parts {
		if !isIdent(part) {
			return invalid("identifier %q is not a plain column name", s)
		}
	}
	return nil
}

// ---- lexer ----

type tokKind int

const (
	tIdent tokKind = iota
	tString
	tSymbol
	tPlaceholder
)

type token struct {
	kind tokKind
	text string
}

func tokenize(s string) ([]token, error) {
	var toks []token
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		tok, n, err := lexToken(s[i:])
		if err != nil {
			return nil, err
		}
		toks = append(toks, tok)
		i += n
	}
	return toks, nil
}

// lexToken reads one token from the start of s and returns it with its byte length.
func lexToken(s string) (token, int, error) {
	c := s[0]
	switch {
	case c == '?':
		return token{tPlaceholder, "?"}, 1, nil
	case isIdentStart(c):
		j := 1
		for j < len(s) && isIdentPart(s[j]) {
			j++
		}
		if j > maxIdentifierLen {
			return token{}, 0, invalid("identifier too long")
		}
		return token{tIdent, s[:j]}, j, nil
	case c == '\'':
		j := 1
		for j < len(s) && s[j] != '\'' {
			if !isJSONKeyChar(s[j]) {
				return token{}, 0, invalid("character %q not allowed in quoted name", s[j])
			}
			j++
		}
		if j >= len(s) || j == 1 || j-1 > maxJSONPathKeyLen {
			return token{}, 0, invalid("unterminated, empty or oversized quoted name")
		}
		return token{tString, s[1:j]}, j + 1, nil
	}
	sym, n := matchSymbol(s)
	if n == 0 {
		return token{}, 0, invalid("character %q not allowed", rune(c))
	}
	return token{tSymbol, sym}, n, nil
}

func matchSymbol(s string) (string, int) {
	// Longest symbols first. "--" (comment) can never form: '-' only appears in "->"/"->>".
	for _, sym := range [...]string{"->>", "->", "<=", ">=", "<>", "!=", "@>", "<@", "@@", "=", "<", ">", "(", ")", ",", "."} {
		if strings.HasPrefix(s, sym) {
			return sym, len(sym)
		}
	}
	return "", 0
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

func isIdent(s string) bool {
	if s == "" || len(s) > maxIdentifierLen || !isIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isIdentPart(s[i]) {
			return false
		}
	}
	return true
}

func isJSONKeyChar(c byte) bool { return isIdentPart(c) || c == '-' }

func isRegConfig(s string) bool {
	if s == "" || len(s) > maxIdentifierLen {
		return false
	}
	for _, r := range s {
		if r > unicode.MaxASCII || (r != '_' && !unicode.IsLetter(r)) {
			return false
		}
	}
	return true
}

// ---- parser ----

type tokParser struct {
	toks []token
	pos  int
}

func (p *tokParser) done() bool { return p.pos >= len(p.toks) }

func (p *tokParser) peek() (token, bool) {
	if p.done() {
		return token{}, false
	}
	return p.toks[p.pos], true
}

func (p *tokParser) acceptWord(word string) bool {
	t, ok := p.peek()
	if ok && t.kind == tIdent && strings.EqualFold(t.text, word) {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) acceptSymbol(sym string) bool {
	t, ok := p.peek()
	if ok && t.kind == tSymbol && t.text == sym {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) acceptPlaceholder() bool {
	t, ok := p.peek()
	if ok && t.kind == tPlaceholder {
		p.pos++
		return true
	}
	return false
}

// takeQualifiedIdent consumes ident [ "." ident ].
func (p *tokParser) takeQualifiedIdent() []token {
	t, ok := p.peek()
	if !ok || t.kind != tIdent || isKeyword(t.text) {
		return nil
	}
	start := p.pos
	p.pos++
	if p.acceptSymbol(".") {
		t2, ok2 := p.peek()
		if !ok2 || t2.kind != tIdent {
			p.pos = start
			return nil
		}
		p.pos++
	}
	return p.toks[start:p.pos]
}

// takeColumnExpr consumes a qualified identifier followed by any jsonb path steps.
func (p *tokParser) takeColumnExpr() []token {
	toks := p.takeQualifiedIdent()
	if toks == nil {
		return nil
	}
	start := p.pos - len(toks)
	for {
		save := p.pos
		if !p.acceptSymbol("->") && !p.acceptSymbol("->>") {
			break
		}
		t, ok := p.peek()
		if !ok || t.kind != tString {
			p.pos = save
			break
		}
		p.pos++
	}
	return p.toks[start:p.pos]
}

func isKeyword(s string) bool {
	switch strings.ToLower(s) {
	case "and", "or", "not", "in", "is", "null", "like", "ilike", "select", "union",
		"true", "false", "asc", "desc", "nulls":
		return true
	}
	return false
}

// renderColumnExpr validates the root column and renders the canonical lhs.
func renderColumnExpr(toks []token, validateColumn func(string) error) (string, error) {
	var b strings.Builder
	i := 0
	root := strings.ToLower(toks[0].text)
	i++
	if i < len(toks) && toks[i].kind == tSymbol && toks[i].text == "." {
		root += "." + strings.ToLower(toks[i+1].text)
		i += 2
	}
	if err := ValidateIdentifier(root); err != nil {
		return "", err
	}
	if err := validateColumn(root); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSearchFilter, err)
	}
	b.WriteString(root)
	depth := 0
	for ; i+1 < len(toks); i += 2 {
		depth++
		if depth > maxJSONPathDepth {
			return "", invalid("jsonb path too deep")
		}
		b.WriteString(" " + toks[i].text + " '" + toks[i+1].text + "'")
	}
	if i != len(toks) {
		return "", invalid("malformed column expression")
	}
	return b.String(), nil
}

func parseColumnExpr(expr string, validateColumn func(string) error) (string, error) {
	toks, err := tokenize(expr)
	if err != nil {
		return "", err
	}
	p := &tokParser{toks: toks}
	colToks := p.takeColumnExpr()
	if colToks == nil || !p.done() {
		return "", invalid("column %q is not a column or jsonb path", expr)
	}
	return renderColumnExpr(colToks, validateColumn)
}

func comparisonOperator(sym string) (Operator, bool) {
	switch sym {
	case "=":
		return OpEq, true
	case "<>", "!=":
		return OpNotEq, true
	case "<":
		return OpLt, true
	case "<=":
		return OpLte, true
	case ">":
		return OpGt, true
	case ">=":
		return OpGte, true
	case "@>":
		return OpContains, true
	case "<@":
		return OpContainedBy, true
	}
	return "", false
}

func (p *tokParser) parsePredicate(lhs string, value any) (CompiledFilter, error) {
	one := func(op Operator) (CompiledFilter, error) {
		if !p.acceptPlaceholder() {
			return CompiledFilter{}, invalid("operator %s must be followed by ?", op)
		}
		return CompiledFilter{SQL: lhs + " " + string(op) + " ?", Args: []any{value}}, nil
	}

	t, _ := p.peek()
	if t.kind == tSymbol {
		if t.text == "@@" {
			p.pos++
			return p.parseTextSearch(lhs, value)
		}
		if op, ok := comparisonOperator(t.text); ok {
			p.pos++
			return one(op)
		}
		return CompiledFilter{}, invalid("operator %q is not allowed", t.text)
	}

	switch {
	case p.acceptWord("LIKE"):
		return one(OpLike)
	case p.acceptWord("ILIKE"):
		return one(OpILike)
	case p.acceptWord("IN"):
		return p.parseIn(lhs, OpIn, value)
	case p.acceptWord("NOT"):
		switch {
		case p.acceptWord("LIKE"):
			return one(OpNotLike)
		case p.acceptWord("ILIKE"):
			return one(OpNotILike)
		case p.acceptWord("IN"):
			return p.parseIn(lhs, OpNotIn, value)
		}
		return CompiledFilter{}, invalid("NOT must be followed by LIKE, ILIKE or IN")
	case p.acceptWord("IS"):
		op := OpIsNull
		if p.acceptWord("NOT") {
			op = OpIsNotNull
		}
		if !p.acceptWord("NULL") {
			return CompiledFilter{}, invalid("IS must be followed by [NOT] NULL")
		}
		if !isEmptyValue(value) {
			return CompiledFilter{}, invalid("%s takes no value", op)
		}
		return CompiledFilter{SQL: lhs + " " + string(op)}, nil
	}
	return CompiledFilter{}, invalid("unsupported operator %q", t.text)
}

func (p *tokParser) parseIn(lhs string, op Operator, value any) (CompiledFilter, error) {
	paren := p.acceptSymbol("(")
	if !p.acceptPlaceholder() {
		return CompiledFilter{}, invalid("%s must be followed by ?", op)
	}
	if paren && !p.acceptSymbol(")") {
		return CompiledFilter{}, invalid("unbalanced parenthesis after %s", op)
	}
	return CompiledFilter{SQL: lhs + " " + string(op) + " ?", Args: []any{value}}, nil
}

func (p *tokParser) parseTextSearch(lhs string, value any) (CompiledFilter, error) {
	t, ok := p.peek()
	if !ok || t.kind != tIdent {
		return CompiledFilter{}, invalid("@@ must be followed by a tsquery function")
	}
	fn := strings.ToLower(t.text)
	if !isTSFunction(fn) {
		return CompiledFilter{}, invalid("function %q is not allowed after @@", t.text)
	}
	p.pos++
	if !p.acceptSymbol("(") {
		return CompiledFilter{}, invalid("%s must be called", fn)
	}
	config := ""
	if t2, ok2 := p.peek(); ok2 && t2.kind == tString {
		config = t2.text
		p.pos++
		if !p.acceptSymbol(",") {
			return CompiledFilter{}, invalid("%s config must be followed by a comma", fn)
		}
	}
	if !p.acceptPlaceholder() || !p.acceptSymbol(")") {
		return CompiledFilter{}, invalid("%s takes exactly one ? argument", fn)
	}
	return compileTextSearch(lhs, fn, config, value)
}

func isEmptyValue(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	return ok && s == ""
}
