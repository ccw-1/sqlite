package sqlite

import (
	"sort"
	"strings"
)

// completionRelation answers `SELECT * FROM completion(PREFIX)`, the shell's
// completion helper. It is eponymous only, like the C extension: CREATE
// VIRTUAL TABLE refuses the module name. The candidate set is this engine's
// own (SQL keywords plus schema object names that start with the last word of
// the prefix) rather than a copy of the shell's list.
func (db *DB) completionRelation(args []qexpr) ([]string, [][]Value, error) {
	prefix := ""
	if len(args) > 0 {
		v, ok := constantValue(args[0])
		if !ok || v.Kind != KindText {
			return nil, nil, errf("%w: completion needs a constant prefix", ErrSyntax)
		}
		prefix = v.Text(EncUTF8)
	}
	if len(args) > 1 {
		return nil, nil, errf("%w: completion takes one prefix", ErrSyntax)
	}
	names := []string{"candidate"}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s == "" || seen[strings.ToLower(s)] {
			return
		}
		seen[strings.ToLower(s)] = true
		out = append(out, s)
	}
	word := lastCompletionWord(prefix)
	qualifier := ""
	if dot := strings.LastIndexByte(word, '.'); dot >= 0 {
		qualifier, word = word[:dot], word[dot+1:]
	}
	if qualifier == "" {
		for _, kw := range sqlKeywords {
			if strings.HasPrefix(strings.ToLower(kw), strings.ToLower(word)) {
				add(kw)
			}
		}
	}
	entries, err := db.entries()
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if qualifier != "" && !strings.EqualFold(e.Name, qualifier) {
			continue
		}
		if qualifier == "" && (e.Type == "table" || e.Type == "view") {
			if strings.HasPrefix(strings.ToLower(e.Name), strings.ToLower(word)) {
				add(e.Name)
			}
		}
	}
	// Column names of the tables the prefix mentions, or of every table when
	// it mentions none.
	mentioned := completionMentionedTables(prefix)
	for _, e := range entries {
		if e.Type != "table" {
			continue
		}
		if len(mentioned) > 0 && !mentioned[strings.ToLower(e.Name)] {
			continue
		}
		if qualifier != "" && !strings.EqualFold(e.Name, qualifier) {
			continue
		}
		tab, err := db.tableLookup(e.Name)
		if err != nil || tab == nil {
			continue
		}
		for _, c := range tab.Columns {
			if strings.HasPrefix(strings.ToLower(c.Name), strings.ToLower(word)) {
				add(c.Name)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	rows := make([][]Value, 0, len(out))
	for _, s := range out {
		rows = append(rows, []Value{Text(s)})
	}
	return names, rows, nil
}

// lastCompletionWord returns the word being typed, with any qualifier: letters
// and digits end the word, and an identifier before a dot is kept.
func lastCompletionWord(s string) string {
	i := len(s)
	for i > 0 {
		c := s[i-1]
		if c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 || c == '.' {
			i--
			continue
		}
		break
	}
	return s[i:]
}

// completionMentionedTables collects the table names a prefix names after FROM,
// JOIN, UPDATE or INTO.
func completionMentionedTables(s string) map[string]bool {
	out := map[string]bool{}
	fields := strings.Fields(s)
	for i, f := range fields {
		switch strings.ToUpper(f) {
		case "FROM", "JOIN", "UPDATE", "INTO":
			if i+1 < len(fields) {
				name := strings.ToLower(strings.Trim(fields[i+1], "();,."))
				if name != "" {
					out[name] = true
				}
			}
		}
	}
	return out
}

// sqlKeywords is the completion vocabulary: the words the parser recognises,
// without ordering or duplicates.
var sqlKeywords = []string{
	"ABORT", "ACTION", "ADD", "AFTER", "ALL", "ALTER", "ALWAYS", "ANALYZE", "AND", "AS",
	"ASC", "ATTACH", "AUTOINCREMENT", "BEFORE", "BEGIN", "BETWEEN", "BY", "CASCADE", "CASE",
	"CAST", "CHECK", "COLLATE", "COLUMN", "COMMIT", "CONFLICT", "CONSTRAINT", "CREATE",
	"CROSS", "CURRENT", "CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "DATABASE",
	"DEFAULT", "DEFERRABLE", "DEFERRED", "DELETE", "DESC", "DETACH", "DISTINCT", "DO",
	"DROP", "EACH", "ELSE", "END", "ESCAPE", "EXCEPT", "EXCLUDE", "EXCLUSIVE", "EXISTS",
	"EXPLAIN", "FAIL", "FILTER", "FIRST", "FOLLOWING", "FOR", "FOREIGN", "FROM", "FULL",
	"GENERATED", "GLOB", "GROUP", "GROUPS", "HAVING", "IF", "IGNORE", "IMMEDIATE", "IN",
	"INDEX", "INDEXED", "INITIALLY", "INNER", "INSERT", "INSTEAD", "INTERSECT", "INTO",
	"IS", "ISNULL", "JOIN", "KEY", "LAST", "LEFT", "LIKE", "LIMIT", "MATCH", "NATURAL",
	"NO", "NOT", "NOTHING", "NOTNULL", "NULL", "NULLS", "OF", "OFFSET", "ON", "OR",
	"ORDER", "OTHERS", "OUTER", "OVER", "PARTITION", "PLAN", "PRAGMA", "PRECEDING",
	"PRIMARY", "QUERY", "RAISE", "RANGE", "RECURSIVE", "REFERENCES", "REGEXP", "REINDEX",
	"RELEASE", "RENAME", "REPLACE", "RESTRICT", "RETURNING", "RIGHT", "ROLLBACK", "ROW",
	"ROWS", "SAVEPOINT", "SELECT", "SET", "TABLE", "TEMP", "TEMPORARY", "THEN", "TIES",
	"TO", "TRANSACTION", "TRIGGER", "UNBOUNDED", "UNION", "UNIQUE", "UPDATE", "USING",
	"VACUUM", "VALUES", "VIEW", "VIRTUAL", "WHEN", "WHERE", "WINDOW", "WITH", "WITHOUT",
}
