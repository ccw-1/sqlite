package sqlite

import (
	"fmt"
	"strings"
)

// attachedTarget rewrites a DML target qualified with an attached database
// name. The statement is returned without the schema prefix so it can run on
// that database's own connection.
func (db *DB) attachedTarget(stmt string) (string, *DB, bool, error) {
	s := strings.TrimSpace(stmt)
	kind := ""
	i := 0
	switch {
	case hasWordAt(s, 0, "INSERT"):
		kind = "INSERT"
		i = skipSpace(s, len("INSERT"))
	case hasWordAt(s, 0, "UPDATE"):
		kind = "UPDATE"
		i = skipSpace(s, len("UPDATE"))
	case hasWordAt(s, 0, "DELETE"):
		kind = "DELETE"
		i = skipSpace(s, len("DELETE"))
	default:
		return "", nil, false, nil
	}
	if kind == "INSERT" {
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			i = skipSpace(s, i)
		}
		if !hasWordAt(s, i, "INTO") {
			return "", nil, false, nil
		}
		i = skipSpace(s, i+len("INTO"))
	} else if kind == "UPDATE" {
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			i = skipSpace(s, i)
		}
	} else {
		if !hasWordAt(s, i, "FROM") {
			return "", nil, false, nil
		}
		i = skipSpace(s, i+len("FROM"))
	}
	start := i
	first, next, err := scanName(s, i)
	if err != nil {
		return "", nil, false, nil
	}
	i = skipSpace(s, next)
	if i >= len(s) || s[i] != '.' {
		return "", nil, false, nil
	}
	second, end, err := scanName(s, skipSpace(s, i+1))
	if err != nil {
		return "", nil, true, fmt.Errorf("%w: attached table name", ErrSyntax)
	}
	if strings.EqualFold(first, "main") {
		return s[:start] + quoteIdent(second) + s[end:], db, true, nil
	}
	ad := db.attached[foldName(first)]
	if ad == nil {
		return "", nil, true, fmt.Errorf("%w: no such database: %s", ErrNoTable, first)
	}
	return s[:start] + quoteIdent(second) + s[end:], ad, true, nil
}
