package sqlite

import (
	"fmt"
	"sort"
	"strings"
)

// fts5vocab is the vocabulary of a full text table: one row per term, or per
// term and column, or per term occurrence, read from the table's index in the
// C library's layout.

// fts5VocabSpec parses the module arguments of an fts5vocab table: the target
// table and one of row, col or instance.
func fts5VocabSpec(args string) (target, mode string, err error) {
	parts := splitTopLevel(args)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: fts5vocab needs a table and row, col or instance", ErrSyntax)
	}
	unquote := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
			return s[1 : len(s)-1]
		}
		return s
	}
	target = unquote(parts[0])
	if i := strings.IndexByte(target, '.'); i >= 0 {
		target = target[i+1:]
	}
	mode = strings.ToLower(unquote(parts[1]))
	switch mode {
	case "row", "col", "instance":
	default:
		return "", "", fmt.Errorf("%w: fts5vocab mode %q", ErrSyntax, mode)
	}
	if target == "" {
		return "", "", fmt.Errorf("%w: fts5vocab needs a table", ErrSyntax)
	}
	return target, mode, nil
}

// fts5VocabColumns returns the columns of a vocabulary in one of its modes.
func fts5VocabColumns(mode string) []Column {
	switch mode {
	case "col":
		return []Column{{Name: "term", Type: "TEXT"}, {Name: "col", Type: "TEXT"}, {Name: "doc", Type: "INTEGER"}, {Name: "cnt", Type: "INTEGER"}}
	case "instance":
		return []Column{{Name: "term", Type: "TEXT"}, {Name: "doc", Type: "INTEGER"}, {Name: "col", Type: "TEXT"}, {Name: "offset", Type: "INTEGER"}}
	}
	return []Column{{Name: "term", Type: "TEXT"}, {Name: "doc", Type: "INTEGER"}, {Name: "cnt", Type: "INTEGER"}}
}

// fts5VocabRelation reads the target table's index and answers in the mode the
// vocabulary was created with.
func (db *DB) fts5VocabRelation(tab *Table) ([]string, [][]Value, error) {
	target, mode, err := fts5VocabSpec(tab.ModuleArgs)
	if err != nil {
		return nil, nil, err
	}
	ts, err := db.tableLookup(target)
	if err != nil {
		return nil, nil, err
	}
	if ts == nil || ts.Module != "fts5" {
		return nil, nil, fmt.Errorf("%w: fts5vocab needs an fts5 table", ErrNoTable)
	}
	idx, err := db.fts5ReadIndex(ts)
	if err != nil {
		return nil, nil, err
	}
	terms := make([]string, 0, len(idx.pos))
	for term := range idx.pos {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	cols := fts5VocabColumns(mode)
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	var rows [][]Value
	for _, term := range terms {
		docs := idx.pos[term]
		switch mode {
		case "row":
			occurrences := 0
			for _, d := range docs {
				occurrences += len(d.off)
			}
			rows = append(rows, []Value{Text(term), Int(int64(len(docs))), Int(int64(occurrences))})
		case "col":
			// One row per term and column that holds it.
			type stat struct{ docs, count int }
			byCol := map[int]*stat{}
			for _, d := range docs {
				seenCol := map[int]bool{}
				for i := range d.off {
					col := 0
					if i < len(d.col) {
						col = d.col[i]
					}
					st := byCol[col]
					if st == nil {
						st = &stat{}
						byCol[col] = st
					}
					st.count++
					if !seenCol[col] {
						seenCol[col] = true
						st.docs++
					}
				}
			}
			colNos := make([]int, 0, len(byCol))
			for c := range byCol {
				colNos = append(colNos, c)
			}
			sort.Ints(colNos)
			for _, c := range colNos {
				name := columnNameOf(ts, c)
				st := byCol[c]
				rows = append(rows, []Value{Text(term), Text(name), Int(int64(st.docs)), Int(int64(st.count))})
			}
		case "instance":
			for _, d := range docs {
				for i := range d.off {
					col := 0
					if i < len(d.col) {
						col = d.col[i]
					}
					rows = append(rows, []Value{Text(term), Int(d.rowid), Text(columnNameOf(ts, col)), Int(int64(d.off[i]))})
				}
			}
		}
	}
	return names, rows, nil
}

// columnNameOf names a full text column by number, falling back to the number
// when the table has no such column.
func columnNameOf(tab *Table, col int) string {
	if col >= 0 && col < len(tab.Columns) {
		return tab.Columns[col].Name
	}
	return fmt.Sprintf("c%d", col)
}
