package module

import (
	"fmt"
	"strconv"
	"strings"
)

// A small, deliberately conservative lexical gate for automatic tenant
// predicates. It is not a SQL parser or an authorization mechanism. Only
// one configured single-table SELECT, UPDATE or DELETE is supported. More
// complex SQL must use explicitly reviewed scoping (for example database
// row-level security) rather than claiming automatic tenant scoping.
type tenantSQLToken struct {
	text              string
	start, end, depth int
	param             int
	word              bool
}

func tenantSQLRefusal() error {
	return fmt.Errorf("tenant-scoped SQL refused: unsupported statement, dialect, or parameter binding")
}

func tenantSQLTokens(query string) ([]tenantSQLToken, error) {
	if len(query) == 0 || len(query) > 65536 {
		return nil, tenantSQLRefusal()
	}
	var tokens []tenantSQLToken
	depth := 0
	isLetter := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 0; i < len(query); {
		start := i
		c := query[i]
		if strings.ContainsRune(" \t\r\n", rune(c)) {
			i++
			continue
		}
		t := tenantSQLToken{start: start, depth: depth}
		switch {
		case isLetter(c):
			i++
			for i < len(query) && (isLetter(query[i]) || isDigit(query[i])) {
				i++
			}
			t.word = true
			t.text = strings.ToUpper(query[start:i])
		case c == '\'':
			i++
			closed := false
			for i < len(query) {
				if query[i] == '\\' || query[i] == 0 {
					return nil, tenantSQLRefusal()
				}
				if query[i] != '\'' {
					i++
					continue
				}
				i++
				if i < len(query) && query[i] == '\'' {
					i++
					continue
				}
				closed = true
				break
			}
			if !closed {
				return nil, tenantSQLRefusal()
			}
		case c == '$':
			i++
			for i < len(query) && isDigit(query[i]) {
				i++
			}
			if i == start+1 || start > 0 && (isLetter(query[start-1]) || isDigit(query[start-1])) || i < len(query) && isLetter(query[i]) {
				return nil, tenantSQLRefusal()
			}
			n, err := strconv.Atoi(query[start+1 : i])
			if err != nil || n < 1 || strconv.Itoa(n) != query[start+1:i] {
				return nil, tenantSQLRefusal()
			}
			t.param = n
		case c == '(':
			depth++
			if depth > 64 {
				return nil, tenantSQLRefusal()
			}
			i++
			t.text = "("
		case c == ')':
			depth--
			if depth < 0 {
				return nil, tenantSQLRefusal()
			}
			t.depth = depth
			i++
			t.text = ")"
		case c == ':' && i+1 < len(query) && query[i+1] == ':':
			i += 2
			t.text = "::"
		case c == '-' && i+1 < len(query) && query[i+1] == '-' || c == '/' && i+1 < len(query) && query[i+1] == '*':
			return nil, tenantSQLRefusal()
		case isDigit(c) || strings.ContainsRune(".,=<>!+-*/%|&^~", rune(c)):
			i++
			t.text = query[start:i]
		default:
			// Refuse quoted identifiers, dollar quotes, comments, multiple
			// statements and alternate/named placeholder syntax.
			return nil, tenantSQLRefusal()
		}
		t.end = i
		tokens = append(tokens, t)
	}
	if depth != 0 || len(tokens) == 0 {
		return nil, tenantSQLRefusal()
	}
	return tokens, nil
}

// tenantSQLRelation accepts one unquoted table, optional schema and alias.
// Excluding joins, subqueries, table functions and multiple sources keeps
// the generated qualified partition predicate unambiguous.
func tenantSQLRelation(query string, tokens []tenantSQLToken) (string, bool) {
	if len(tokens) == 0 || !tokens[0].word {
		return "", false
	}
	qualifier := tokens[0]
	i := 1
	if i < len(tokens) && tokens[i].text == "." {
		i++
		if i >= len(tokens) || !tokens[i].word {
			return "", false
		}
		qualifier = tokens[i]
		i++
	}
	if i < len(tokens) {
		if tokens[i].text == "AS" {
			i++
		}
		if i+1 != len(tokens) || !tokens[i].word {
			return "", false
		}
		qualifier = tokens[i]
	}
	// Qualify the actual table/alias, not an unqualified output alias.
	// SQLite may otherwise resolve a SELECT result alias in WHERE.
	return query[qualifier.start:qualifier.end], true
}

func tenantSQLAssignments(tokens []tenantSQLToken, key string) bool {
	for len(tokens) > 0 {
		// Only a simple column assignment, not tuple assignment or
		// assignment to the actual tenant partition key.
		if len(tokens) < 3 || !tokens[0].word || tokens[1].text != "=" || strings.EqualFold(tokens[0].text, key) {
			return false
		}
		i := 2
		for i < len(tokens) && tokens[i].text != "," {
			i++
		}
		if i == len(tokens) {
			return true
		}
		tokens = tokens[i+1:]
	}
	return false
}

// tenantScopedSQL adds one bound predicate before known trailing clauses.
// Numbered SQLite placeholders preserve the caller's binding identity even
// when repeated/out-of-order or when the additional predicate precedes a
// previously supplied ORDER/LIMIT parameter. Ordinary SQL is unaffected.
func tenantScopedSQL(query, key, driver string, paramCount int, readOnly bool) (string, error) {
	keyTokens, keyErr := tenantSQLTokens(key)
	if keyErr != nil || len(keyTokens) != 1 || !keyTokens[0].word || keyTokens[0].start != 0 || keyTokens[0].end != len(key) || !isPostgresDriver(driver) && !isSQLiteDriver(driver) || paramCount < 0 || paramCount > 65534 {
		return "", tenantSQLRefusal()
	}
	query = strings.TrimSpace(query)
	if strings.HasSuffix(query, ";") {
		query = strings.TrimSpace(strings.TrimSuffix(query, ";"))
	}
	tokens, err := tenantSQLTokens(query)
	if err != nil {
		return "", err
	}
	if !tokens[0].word || tokens[0].depth != 0 {
		return "", tenantSQLRefusal()
	}
	kind := tokens[0].text
	if readOnly && kind != "SELECT" || !readOnly && kind != "UPDATE" && kind != "DELETE" {
		return "", tenantSQLRefusal()
	}
	seen := make(map[int]bool)
	var top []tenantSQLToken
	for i, t := range tokens {
		if t.param != 0 {
			if t.param > paramCount {
				return "", tenantSQLRefusal()
			}
			seen[t.param] = true
		}
		if t.word && i != 0 {
			switch t.text {
			case "SELECT", "WITH", "UNION", "INTERSECT", "EXCEPT", "JOIN", "USING", "INTO", "INSERT", "DELETE", "MERGE", "COPY", "CREATE", "ALTER", "DROP", "TRUNCATE", "VALUES", "WINDOW", "FETCH", "ONLY", "TABLESAMPLE":
				return "", tenantSQLRefusal()
			case "UPDATE":
				if t.depth != 0 || kind != "SELECT" {
					return "", tenantSQLRefusal()
				}
			}
		}
		if t.depth == 0 {
			top = append(top, t)
		}
	}
	if len(seen) != paramCount {
		return "", tenantSQLRefusal()
	}
	where, tail, from, set := -1, len(top), -1, -1
	for i, t := range top {
		if i == 0 || !t.word {
			continue
		}
		switch t.text {
		case "FROM":
			if from >= 0 || kind == "UPDATE" {
				return "", tenantSQLRefusal()
			}
			from = i
		case "SET":
			if set >= 0 || kind != "UPDATE" {
				return "", tenantSQLRefusal()
			}
			set = i
		case "WHERE":
			if where >= 0 || i >= tail {
				return "", tenantSQLRefusal()
			}
			where = i
		case "ORDER", "GROUP":
			if i+1 >= len(top) || top[i+1].text != "BY" {
				return "", tenantSQLRefusal()
			}
			if tail == len(top) {
				tail = i
			}
		case "HAVING", "LIMIT", "OFFSET", "RETURNING", "FOR":
			if kind == "SELECT" && t.text == "RETURNING" || kind != "SELECT" && t.text == "FOR" {
				return "", tenantSQLRefusal()
			}
			if tail == len(top) {
				tail = i
			}
		}
	}
	end := tail
	if where >= 0 {
		end = where
	}
	var qualifier string
	var valid bool
	if kind == "SELECT" || kind == "DELETE" {
		if from < 1 || from >= end || kind == "DELETE" && from != 1 {
			return "", tenantSQLRefusal()
		}
		qualifier, valid = tenantSQLRelation(query, top[from+1:end])
	} else {
		if set < 2 || set >= end || !tenantSQLAssignments(top[set+1:end], key) {
			return "", tenantSQLRefusal()
		}
		qualifier, valid = tenantSQLRelation(query, top[1:set])
	}
	if !valid {
		return "", tenantSQLRefusal()
	}
	if where >= 0 && where+1 >= tail {
		return "", tenantSQLRefusal()
	}
	offset := len(query)
	if tail < len(top) {
		offset = top[tail].start
	}
	render := func(start, end int) string {
		if !isSQLiteDriver(driver) {
			return query[start:end]
		}
		var b strings.Builder
		pos := start
		for _, t := range tokens {
			if t.param == 0 || t.start < start || t.end > end {
				continue
			}
			b.WriteString(query[pos:t.start])
			fmt.Fprintf(&b, "?%d", t.param)
			pos = t.end
		}
		b.WriteString(query[pos:end])
		return b.String()
	}
	marker := "$"
	if isSQLiteDriver(driver) {
		marker = "?"
	}
	predicate := fmt.Sprintf("%s.%s = %s%d", qualifier, key, marker, paramCount+1)
	var scoped string
	if where >= 0 {
		scoped = strings.TrimSpace(render(0, top[where].start)) + " WHERE (" + strings.TrimSpace(render(top[where].end, offset)) + ") AND " + predicate
	} else {
		scoped = strings.TrimSpace(render(0, offset)) + " WHERE " + predicate
	}
	if tail < len(top) {
		scoped += " " + strings.TrimSpace(render(offset, len(query)))
	}
	return scoped, nil
}
