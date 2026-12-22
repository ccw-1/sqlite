package sqlite

import (
	"fmt"
	"strings"
)

// attachedDDL rewrites a schema-qualified DDL target to run on its attached
// database. Only the object name is rewritten; table references inside the
// statement stay unqualified and resolve in that database.
func (db *DB) attachedDDL(stmt string) (string, *DB, bool, error) {
	s := strings.TrimSpace(stmt)
	i := 0
	object := ""
	switch {
	case hasWordAt(s, 0, "CREATE"):
		i = skipSpace(s, len("CREATE"))
		if hasWordAt(s, i, "UNIQUE") {
			i = skipSpace(s, i+len("UNIQUE"))
		}
		for _, w := range []string{"TABLE", "INDEX", "VIEW", "TRIGGER"} {
			if hasWordAt(s, i, w) {
				object = w
				i = skipSpace(s, i+len(w))
				break
			}
		}
		if object == "" {
			return "", nil, false, nil
		}
		if hasWordAt(s, i, "IF") {
			i = skipSpace(s, i+2)
			if !hasWordAt(s, i, "NOT") {
				return "", nil, false, nil
			}
			i = skipSpace(s, i+3)
			if !hasWordAt(s, i, "EXISTS") {
				return "", nil, false, nil
			}
			i = skipSpace(s, i+len("EXISTS"))
		}
	case hasWordAt(s, 0, "DROP"):
		i = skipSpace(s, len("DROP"))
		for _, w := range []string{"TABLE", "INDEX", "VIEW", "TRIGGER"} {
			if hasWordAt(s, i, w) {
				object = w
				i = skipSpace(s, i+len(w))
				break
			}
		}
		if object == "" {
			return "", nil, false, nil
		}
		if hasWordAt(s, i, "IF") {
			i = skipSpace(s, i+2)
			if !hasWordAt(s, i, "EXISTS") {
				return "", nil, false, nil
			}
			i = skipSpace(s, i+len("EXISTS"))
		}
	case hasWordAt(s, 0, "ALTER"):
		i = skipSpace(s, len("ALTER"))
		if !hasWordAt(s, i, "TABLE") {
			return "", nil, false, nil
		}
		object = "TABLE"
		i = skipSpace(s, i+len("TABLE"))
	case hasWordAt(s, 0, "ANALYZE"):
		i = skipSpace(s, len("ANALYZE"))
		object = "ANALYZE"
	case hasWordAt(s, 0, "REINDEX"):
		i = skipSpace(s, len("REINDEX"))
		object = "REINDEX"
	default:
		return "", nil, false, nil
	}
	if i >= len(s) {
		return "", nil, false, nil
	}
	start := i
	first, next, err := scanName(s, i)
	if err != nil {
		return "", nil, true, fmt.Errorf("%w: attached %s name", ErrSyntax, object)
	}
	i = skipSpace(s, next)
	if i >= len(s) || s[i] != '.' {
		return "", nil, false, nil
	}
	second, end, err := scanName(s, skipSpace(s, i+1))
	if err != nil {
		return "", nil, true, fmt.Errorf("%w: attached %s name", ErrSyntax, object)
	}
	if strings.EqualFold(first, "main") {
		return s[:start] + quoteIdent(second) + s[end:], db, true, nil
	}
	if strings.EqualFold(first, "temp") {
		tmp, err := db.ensureTemp()
		if err != nil {
			return "", nil, true, err
		}
		return s[:start] + quoteIdent(second) + s[end:], tmp, true, nil
	}
	ad := db.attached[foldName(first)]
	if ad == nil {
		return "", nil, true, fmt.Errorf("%w: no such database: %s", ErrNoTable, first)
	}
	return s[:start] + quoteIdent(second) + s[end:], ad, true, nil
}
