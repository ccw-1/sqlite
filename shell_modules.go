package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The fsdir and tables_used shell extensions.

// fileModeBits turns an os.FileMode into the st_mode value fsdir reports.
func fileModeBits(info os.FileInfo) uint32 {
	m := uint32(info.Mode().Perm())
	switch {
	case info.IsDir():
		m |= 0o040000
	case info.Mode()&os.ModeSymlink != 0:
		m |= 0o120000
	case info.Mode().IsRegular():
		m |= 0o100000
	}
	if info.Mode()&os.ModeSetuid != 0 {
		m |= 0o4000
	}
	if info.Mode()&os.ModeSetgid != 0 {
		m |= 0o2000
	}
	if info.Mode()&os.ModeSticky != 0 {
		m |= 0o1000
	}
	return m
}

func fsdirRelation(args []qexpr) ([]string, [][]Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return nil, nil, fmt.Errorf("%w: fsdir needs a file name", ErrSyntax)
	}
	vals := make([]Value, len(args))
	for i, a := range args {
		v, err := a.eval(0, nil)
		if err != nil {
			return nil, nil, err
		}
		vals[i] = v
	}
	display := funcBytesText(vals[0])
	fsPath := display
	if len(vals) == 2 {
		fsPath = filepath.Join(funcBytesText(vals[1]), display)
	}
	names := []string{"name", "mode", "mtime", "data", "level"}
	var rows [][]Value
	var walk func(display, path string, level int) error
	walk = func(display, path string, level int) error {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("cannot stat file: %s", path)
		}
		data := Null()
		if info.Mode().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			data = Blob(body)
		}
		rows = append(rows, []Value{
			Text(display), Int(int64(fileModeBits(info))), Int(info.ModTime().Unix()), data, Int(int64(level)),
		})
		if !info.IsDir() {
			return nil
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := walk(display+"/"+e.Name(), filepath.Join(path, e.Name()), level+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(display, fsPath, 1); err != nil {
		return nil, nil, err
	}
	for i := range rows {
		rows[i] = append(rows[i], Int(int64(i+1)))
	}
	return names, rows, nil
}

// tableRef is one table referenced by a statement.
type tableRef struct {
	schema string
	name   string
	wr     bool
}

// scanTableRefs finds the tables a statement reads or writes. It is a token
// scan, not a full parse, because tables_used accepts anything a prepare
// accepts.
func scanTableRefs(sql string) []tableRef {
	toks, err := lexSQL(sql)
	if err != nil {
		return nil
	}
	isWord := func(t sqlTok, w string) bool {
		return t.kind == tokIdent && strings.EqualFold(t.text, w)
	}
	// Collect CTE names so they are not reported as tables.
	ctes := map[string]bool{}
	for i := 0; i < len(toks); i++ {
		if !isWord(toks[i], "WITH") {
			continue
		}
		j := i + 1
		for j < len(toks) && toks[j].kind == tokIdent {
			ctes[foldName(toks[j].text)] = true
			j++
			if j < len(toks) && toks[j].kind == tokPunct && toks[j].text == "(" {
				depth := 0
				for ; j < len(toks); j++ {
					if toks[j].kind == tokPunct && toks[j].text == "(" {
						depth++
					} else if toks[j].kind == tokPunct && toks[j].text == ")" {
						depth--
						if depth == 0 {
							j++
							break
						}
					}
				}
			}
			if j < len(toks) && toks[j].kind == tokPunct && toks[j].text == "," {
				j++
				continue
			}
			break
		}
		i = j - 1
	}
	var refs []tableRef
	add := func(name string, wr bool) {
		if name == "" || name == "(" {
			return
		}
		if ctes[foldName(name)] {
			return
		}
		refs = append(refs, tableRef{name: name, wr: wr})
	}
	// tableName reads a schema qualified name at i and returns the next index.
	tableName := func(i int) (string, int) {
		if i >= len(toks) || toks[i].kind != tokIdent {
			return "", i
		}
		name := toks[i].text
		i++
		for i+1 < len(toks) && toks[i].kind == tokPunct && toks[i].text == "." {
			name = toks[i+1].text
			i += 2
		}
		return name, i
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case isWord(t, "FROM"), isWord(t, "JOIN"):
			j := i + 1
			for {
				name, next := tableName(j)
				if name == "" {
					break
				}
				add(name, false)
				j = next
				// Skip an alias.
				if j < len(toks) && isWord(toks[j], "AS") {
					j++
				}
				if j < len(toks) && toks[j].kind == tokIdent && !isReservedAfterTable(toks[j].text) {
					j++
				}
				if j < len(toks) && toks[j].kind == tokPunct && toks[j].text == "," {
					j++
					continue
				}
				break
			}
		case isWord(t, "INTO"):
			if i > 0 && isWord(toks[i-1], "INSERT") {
				if name, next := tableName(i + 1); name != "" {
					add(name, true)
					i = next - 1
				}
			}
		case isWord(t, "UPDATE"):
			if name, next := tableName(i + 1); name != "" {
				add(name, true)
				i = next - 1
			}
		case isWord(t, "DELETE"):
			if i+2 < len(toks) && isWord(toks[i+1], "FROM") {
				if name, next := tableName(i + 2); name != "" {
					// The rows are read before they are deleted, and the C
					// module reports both accesses.
					add(name, false)
					add(name, true)
					i = next - 1
				}
			}
		}
	}
	return refs
}

// isReservedAfterTable lists words that end a table reference rather than
// naming an alias.
func isReservedAfterTable(w string) bool {
	switch strings.ToUpper(w) {
	case "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "ON", "USING", "JOIN", "LEFT",
		"RIGHT", "FULL", "INNER", "CROSS", "NATURAL", "OUTER", "UNION", "INTERSECT",
		"EXCEPT", "SET", "VALUES", "RETURNING", "WINDOW", "AS":
		return true
	}
	return false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (db *DB) tablesUsedRelation(args []qexpr) ([]string, [][]Value, error) {
	if len(args) != 1 {
		return nil, nil, fmt.Errorf("%w: tables_used needs a statement", ErrSyntax)
	}
	v, err := args[0].eval(0, nil)
	if err != nil {
		return nil, nil, err
	}
	sql := funcBytesText(v)
	names := []string{"type", "schema", "name", "wr", "subprog"}
	tables, err := db.tables()
	if err != nil {
		return nil, nil, err
	}
	byName := map[string]*Table{}
	for _, t := range tables {
		byName[foldName(t.Name)] = t
	}
	var rows [][]Value
	seen := map[string]bool{}
	var addTable func(ref tableRef, depth int) error
	addTable = func(ref tableRef, depth int) error {
		if depth > 16 {
			return nil
		}
		if view := db.viewLookup(ref.name); view != nil {
			for _, sub := range scanTableRefs(view.Text) {
				if err := addTable(sub, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		entry, ok := byName[foldName(ref.name)]
		if !ok || entry.Virtual {
			return nil
		}
		key := foldName(entry.Name)
		if ref.wr {
			key += "!"
		}
		if seen[key] {
			return nil
		}
		seen[key] = true
		rows = append(rows, []Value{Text("table"), Text("main"), Text(entry.Name), BoolInt(ref.wr), Null(), Int(int64(len(rows) + 1))})
		return nil
	}
	for _, ref := range scanTableRefs(sql) {
		if err := addTable(ref, 0); err != nil {
			return nil, nil, err
		}
	}
	return names, rows, nil
}

// BoolInt renders a bool as SQLite's integer.
func BoolInt(b bool) Value {
	if b {
		return Int(1)
	}
	return Int(0)
}
