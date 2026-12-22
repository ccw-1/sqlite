package sqlite

import (
	"fmt"
	"strings"
)

// validateSQL parses a statement without executing it. Subqueries are replaced
// by fake scalar results so that correlated and non-correlated inner syntax is
// checked without needing an outer row.
func validateSQL(sql string) error {
	s := strings.TrimSpace(sql)
	if s == "" {
		return fmt.Errorf("%w: empty statement", ErrSyntax)
	}
	bound := maskParams(s)
	bound, err := expandSubqueries(bound, func(inner string) (*Rows, error) {
		if err := validateSQL(inner); err != nil {
			return nil, err
		}
		return &Rows{cols: []string{"x"}, data: [][]Value{{Null()}}}, nil
	}, false, nil)
	if err != nil {
		return err
	}
	switch {
	case hasWordAt(bound, 0, "WITH"):
		// A WITH clause is accepted at prepare time as well: its body and each of its
		// CTE bodies are validated, which is what the C library does when it prepares one.
		defs, _, body, err := parseWith(bound)
		if err != nil {
			return err
		}
		for _, d := range defs {
			if err := validateSQL(d.query); err != nil {
				return err
			}
		}
		return validateSQL(body)
	case hasWordAt(bound, 0, "VALUES"):
		_, err := parseSelect(bound)
		return err
	case hasWordAt(bound, 0, "SELECT"):
		// A compound SELECT is one statement with several branches, and parseSelect only
		// sees the first one, so each branch is validated here.
		if parts, _, ok := splitTopLevelCompound(bound); ok {
			for _, part := range parts {
				if err := validateSQL(part); err != nil {
					return err
				}
			}
			return nil
		}
		_, err := parseSelect(bound)
		return err
	case hasWordAt(bound, 0, "UPDATE"):
		_, err := parseUpdate(bound)
		return err
	case hasWordAt(bound, 0, "DELETE"):
		_, err := parseDelete(bound)
		return err
	case hasWordAt(bound, 0, "INSERT"):
		return validateInsert(bound)
	case hasWordAt(bound, 0, "PRAGMA"):
		_, _, _, _, _, err := parsePragma(bound)
		return err
	case hasWordAt(bound, 0, "ALTER"):
		if isAlterTable(bound) {
			if isAlterRenameColumn(bound) {
				_, _, _, err := parseAlterRenameColumn(bound)
				return err
			}
			if isAlterRename(bound) {
				_, _, err := parseAlterRename(bound)
				return err
			}
			if isAlterDropColumn(bound) {
				_, _, err := parseAlterDropColumn(bound)
				return err
			}
			_, _, err := parseAlterAdd(bound)
			return err
		}
		return fmt.Errorf("%w: ALTER statement", ErrUnsupported)
	case hasWordAt(bound, 0, "ANALYZE"):
		_, err := parseAnalyze(bound)
		return err
	case hasWordAt(bound, 0, "REINDEX"):
		_, err := parseReindex(bound)
		return err
	case hasWordAt(bound, 0, "DROP"):
		switch {
		case isDropView(bound):
			_, _, err := parseDropView(bound)
			return err
		case isDropTable(bound):
			_, _, err := parseDropObject(bound, "TABLE")
			return err
		case isDropIndex(bound):
			_, _, err := parseDropObject(bound, "INDEX")
			return err
		case isDropTrigger(bound):
			_, _, err := parseDropObject(bound, "TRIGGER")
			return err
		}
		return fmt.Errorf("%w: DROP statement", ErrUnsupported)
	case hasWordAt(bound, 0, "CREATE"):
		if isCreateTableAs(bound) {
			_, _, _, err := parseCreateTableAs(bound)
			return err
		}
		if isCreateView(bound) {
			_, err := parseCreateView(bound)
			return err
		}
		if isCreateTrigger(bound) {
			_, err := parseCreateTrigger(bound)
			return err
		}
		if isCreateIndex(bound) {
			_, err := parseCreateIndex(bound)
			return err
		}
		_, _, err := parseCreateTableName(bound)
		return err
	}
	return fmt.Errorf("%w: unsupported statement", ErrSyntax)
}

func validateInsert(sql string) error {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "INSERT") {
		return fmt.Errorf("%w: expected INSERT", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "OR") {
		i = skipSpace(sql, i+2)
		switch {
		case hasWordAt(sql, i, "IGNORE"):
			i = skipSpace(sql, i+6)
		case hasWordAt(sql, i, "REPLACE"):
			i = skipSpace(sql, i+7)
		case hasWordAt(sql, i, "ABORT"):
			i = skipSpace(sql, i+5)
		case hasWordAt(sql, i, "FAIL"):
			i = skipSpace(sql, i+4)
		case hasWordAt(sql, i, "ROLLBACK"):
			i = skipSpace(sql, i+8)
		default:
			return fmt.Errorf("%w: INSERT OR", ErrUnsupported)
		}
	}
	if !hasWordAt(sql, i, "INTO") {
		return fmt.Errorf("%w: expected INTO", ErrSyntax)
	}
	i = skipSpace(sql, i+4)
	if _, next, err := scanName(sql, i); err != nil {
		return err
	} else {
		i = skipSpace(sql, next)
	}
	if i < len(sql) && sql[i] == '(' {
		var body string
		var err error
		body, i, err = scanParen(sql, i)
		if err != nil {
			return err
		}
		for _, part := range splitTopLevel(body) {
			if _, _, err := scanName(strings.TrimSpace(part), 0); err != nil {
				return err
			}
		}
		i = skipSpace(sql, i)
	}
	if hasWordAt(sql, i, "VALUES") {
		i = skipSpace(sql, i+6)
		if i >= len(sql) || sql[i] != '(' {
			return fmt.Errorf("%w: VALUES needs a list", ErrSyntax)
		}
		_, next, err := scanParen(sql, i)
		if err != nil {
			return err
		}
		_ = next
		return nil
	}
	if hasWordAt(sql, i, "SELECT") || hasWordAt(sql, i, "WITH") {
		return nil
	}
	return fmt.Errorf("%w: INSERT requires VALUES or SELECT", ErrSyntax)
}

func maskParams(sql string) string {
	var b strings.Builder
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '\'', '"', '`':
			q := sql[i]
			b.WriteByte(q)
			i++
			for i < len(sql) {
				b.WriteByte(sql[i])
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						b.WriteByte(sql[i+1])
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '[':
			for i < len(sql) {
				b.WriteByte(sql[i])
				if sql[i] == ']' {
					break
				}
				i++
			}
		case '?':
			b.WriteByte('0')
		default:
			b.WriteByte(sql[i])
		}
	}
	return b.String()
}
