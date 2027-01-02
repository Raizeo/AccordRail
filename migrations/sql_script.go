package migrations

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const noTransactionDirective = "no-transaction"

var directiveLine = regexp.MustCompile(`(?i)^\s*--\s*accordrail:(.*)$`)

type migrationDirectives struct {
	noTransaction bool
}

// parseMigrationDirectives reads the "-- accordrail:<name>" lines above the first statement.
// Unknown and misplaced directives are errors, so a typo never changes how a migration runs.
func parseMigrationDirectives(body []byte) (migrationDirectives, error) {
	var directives migrationDirectives
	text := normalizeLineEndings(bytes.TrimPrefix(body, []byte("\ufeff")))
	inHeader := true
	for i, line := range strings.Split(string(text), "\n") {
		match := directiveLine.FindStringSubmatch(line)
		if match == nil {
			trimmed := strings.TrimSpace(line)
			inHeader = inHeader && (trimmed == "" || strings.HasPrefix(trimmed, "--"))
			continue
		}
		name := strings.TrimSpace(match[1])
		if name != noTransactionDirective {
			return migrationDirectives{}, fmt.Errorf("line %d: unknown directive %q (supported: %q)",
				i+1, strings.TrimSpace(line), "-- accordrail:"+noTransactionDirective)
		}
		if !inHeader {
			return migrationDirectives{}, fmt.Errorf("line %d: directive %q must come before the first statement",
				i+1, strings.TrimSpace(line))
		}
		directives.noTransaction = true
	}
	return directives, nil
}

// skipQuoted returns the end of the comment, string, quoted identifier or dollar-quoted
// block that starts at i, or i when none does. An unterminated one runs to the end, and
// PostgreSQL reports it.
func skipQuoted(sql string, i int) int {
	rest := sql[i:]
	switch {
	case strings.HasPrefix(rest, "--"):
		if end := strings.IndexByte(rest, '\n'); end >= 0 {
			return i + end + 1
		}
		return len(sql)
	case strings.HasPrefix(rest, "/*"):
		// PostgreSQL block comments nest.
		depth := 0
		for j := i; j < len(sql); {
			switch {
			case strings.HasPrefix(sql[j:], "/*"):
				depth++
				j += 2
			case strings.HasPrefix(sql[j:], "*/"):
				depth--
				j += 2
				if depth == 0 {
					return j
				}
			default:
				j++
			}
		}
		return len(sql)
	case rest[0] == '\'' || rest[0] == '"':
		quote := rest[0]
		backslashEscapes := quote == '\'' && isEscapeString(sql, i)
		for j := i + 1; j < len(sql); j++ {
			if backslashEscapes && sql[j] == '\\' {
				j++
				continue
			}
			if sql[j] != quote {
				continue
			}
			if j+1 < len(sql) && sql[j+1] == quote {
				j++
				continue
			}
			return j + 1
		}
		return len(sql)
	case rest[0] == '$' && !endsInIdentifier(sql[:i]):
		tag := dollarTag(rest)
		if tag == "" {
			return i
		}
		if end := strings.Index(rest[len(tag):], tag); end >= 0 {
			return i + len(tag) + end + len(tag)
		}
		return len(sql)
	}
	return i
}

func isIdentifierRune(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func endsInIdentifier(sql string) bool {
	r, size := utf8.DecodeLastRuneInString(sql)
	return size > 0 && isIdentifierRune(r)
}

// isEscapeString reports whether the quote at i opens an E'...' string.
func isEscapeString(sql string, i int) bool {
	return i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E') && !endsInIdentifier(sql[:i-1])
}

// dollarTag returns the "$$" or "$tag$" that sql starts with, or "".
func dollarTag(sql string) string {
	for i, r := range sql[1:] {
		if r == '$' {
			return sql[:i+2]
		}
		if !isIdentifierRune(r) || (i == 0 && unicode.IsDigit(r)) {
			return ""
		}
	}
	return ""
}

func isComment(sql string) bool {
	return strings.HasPrefix(sql, "--") || strings.HasPrefix(sql, "/*")
}

// splitSQLStatements splits a script at its top-level semicolons and drops parts that hold
// only comments. Statements outside a transaction have to be sent one by one, because
// PostgreSQL runs a multi-statement string as one implicit transaction.
func splitSQLStatements(sql string) []string {
	sql = strings.TrimPrefix(sql, "\ufeff")
	var statements []string
	start, hasCode := 0, false
	flush := func(end int) {
		if hasCode {
			statements = append(statements, strings.TrimSpace(sql[start:end]))
		}
		start, hasCode = end+1, false
	}
	for i := 0; i < len(sql); {
		if end := skipQuoted(sql, i); end > i {
			hasCode = hasCode || !isComment(sql[i:])
			i = end
			continue
		}
		if sql[i] == ';' {
			flush(i)
		} else if !unicode.IsSpace(rune(sql[i])) {
			hasCode = true
		}
		i++
	}
	flush(len(sql))
	return statements
}

// sqlTokens returns up to limit words, quoted identifiers and symbols, without comments.
func sqlTokens(sql string, limit int) []string {
	var tokens []string
	for i := 0; i < len(sql) && len(tokens) < limit; {
		if end := skipQuoted(sql, i); end > i {
			if !isComment(sql[i:]) {
				tokens = append(tokens, sql[i:end])
			}
			i = end
			continue
		}
		end := i
		for end < len(sql) {
			r, size := utf8.DecodeRuneInString(sql[end:])
			if !isIdentifierRune(r) {
				break
			}
			end += size
		}
		switch {
		case end > i:
			tokens = append(tokens, sql[i:end])
			i = end
		case unicode.IsSpace(rune(sql[i])):
			i++
		default:
			tokens = append(tokens, sql[i:i+1])
			i++
		}
	}
	return tokens
}

// identifierValue folds an unquoted identifier to lower case and unquotes a quoted one.
func identifierValue(token string) string {
	if strings.HasPrefix(token, `"`) {
		return strings.ReplaceAll(strings.Trim(token, `"`), `""`, `"`)
	}
	return strings.ToLower(token)
}

// concurrentIndex is the target of a CREATE INDEX CONCURRENTLY statement.
type concurrentIndex struct {
	name string
	// table is written as in the statement, so that PostgreSQL resolves it the same way.
	table string
}

var errUnnamedConcurrentIndex = errors.New("CREATE INDEX CONCURRENTLY needs an index name, so that a failed build can be found and replaced")

// parseConcurrentIndex reports the index that a statement builds concurrently, if any.
func parseConcurrentIndex(statement string) (concurrentIndex, bool, error) {
	tokens := sqlTokens(statement, 16)
	next := func(words ...string) bool {
		if len(tokens) < len(words) {
			return false
		}
		for i, word := range words {
			if !strings.EqualFold(tokens[i], word) {
				return false
			}
		}
		tokens = tokens[len(words):]
		return true
	}
	qualifiedName := func() []string {
		if len(tokens) == 0 {
			return nil
		}
		parts := tokens[:1]
		for len(tokens) >= 3 && tokens[1] == "." {
			parts = append(parts[:len(parts):len(parts)], tokens[2])
			tokens = tokens[2:]
		}
		tokens = tokens[1:]
		return parts
	}

	if !next("CREATE") {
		return concurrentIndex{}, false, nil
	}
	next("UNIQUE")
	if !next("INDEX", "CONCURRENTLY") {
		return concurrentIndex{}, false, nil
	}
	next("IF", "NOT", "EXISTS")
	if next("ON") {
		return concurrentIndex{}, false, errUnnamedConcurrentIndex
	}
	name := qualifiedName()
	if len(name) == 0 || !next("ON") {
		return concurrentIndex{}, false, fmt.Errorf("cannot read the index name in %q", statement)
	}
	next("ONLY")
	return concurrentIndex{
		name:  identifierValue(name[len(name)-1]),
		table: strings.Join(qualifiedName(), "."),
	}, true, nil
}
