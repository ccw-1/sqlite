package sqlite

import (
	"fmt"
	"os"
	"strings"
)

func (db *DB) ensureTemp() (*DB, error) {
	if db.temp != nil {
		return db.temp, nil
	}
	f, err := os.CreateTemp(db.tempStoreDir, "sqlite-temp-*.db")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	tmp, err := Create(name, Options{})
	if err != nil {
		os.Remove(name)
		return nil, err
	}
	tmp.isTemp = true
	db.temp, db.tempPath = tmp, name
	return tmp, nil
}

func (db *DB) closeTemp() {
	if db.temp != nil {
		_ = db.temp.Close()
		db.temp = nil
	}
	if db.tempPath != "" {
		for _, s := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
			_ = os.Remove(db.tempPath + s)
		}
		db.tempPath = ""
	}
}

func (db *DB) CreateTempTable(sql string) error {
	return db.CreateTempObject(sql)
}

func (db *DB) CreateTempObject(sql string) error {
	tmp, err := db.ensureTemp()
	if err != nil {
		return err
	}
	rewritten := rewriteCreateTemp(sql)
	if rewritten == sql {
		return fmt.Errorf("%w: CREATE TEMP object", ErrSyntax)
	}
	if !hasWordAt(rewritten, 0, "CREATE") {
		return fmt.Errorf("%w: CREATE TEMP object", ErrSyntax)
	}
	i := skipSpace(rewritten, len("CREATE"))
	if !hasWordAt(rewritten, i, "TABLE") && !hasWordAt(rewritten, i, "VIEW") && !hasWordAt(rewritten, i, "TRIGGER") {
		return fmt.Errorf("%w: CREATE TEMP object", ErrUnsupported)
	}
	_, err = tmp.Exec(rewritten)
	return err
}

func rewriteCreateTemp(sql string) string {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "CREATE") {
		return sql
	}
	i := skipSpace(s, len("CREATE"))
	if hasWordAt(s, i, "TEMPORARY") {
		i = skipSpace(s, i+len("TEMPORARY"))
	} else if hasWordAt(s, i, "TEMP") {
		i = skipSpace(s, i+len("TEMP"))
	} else {
		return sql
	}
	return "CREATE " + s[i:]
}

func (db *DB) tempHasTable(name string) (*Table, bool) {
	if db.temp == nil {
		return nil, false
	}
	t, err := db.temp.tableLookup(name)
	if err != nil {
		return nil, false
	}
	return t, true
}

func tempRelation(t *DB, tab *Table, alias string, offset int) (joinTable, error) {
	names := make([]string, len(tab.Columns))
	for i, c := range tab.Columns {
		names[i] = c.Name
	}
	var rows [][]Value
	lease1, err := t.readLock()
	if err != nil {
		return joinTable{}, err
	}
	err = t.scanTable(tab, func(rowid int64, vals []Value) error {
		vals = append([]Value(nil), vals...)
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals[tab.RowidAlias] = Int(rowid)
		}
		rows = append(rows, vals)
		return nil
	})
	t.readUnlock(lease1)
	if err != nil {
		return joinTable{}, err
	}
	return joinTable{rows: rows, names: names, alias: alias, offset: offset}, nil
}

func (db *DB) tempTarget(stmt string) (*DB, bool) {
	if db.temp == nil {
		return nil, false
	}
	if kind, name, ok := dropObjectName(stmt); ok {
		if db.tempHasObject(kind, name) {
			return db.temp, true
		}
		return nil, false
	}
	name, ok := dmlTargetName(stmt)
	if !ok {
		return nil, false
	}
	if _, ok := db.tempHasTable(name); !ok {
		return nil, false
	}
	return db.temp, true
}

func (db *DB) tempHasObject(kind, name string) bool {
	if db.temp == nil {
		return false
	}
	switch kind {
	case "TABLE":
		_, ok := db.tempHasTable(name)
		return ok
	case "VIEW":
		return db.temp.viewLookup(name) != nil
	case "INDEX":
		idx, err := db.temp.indexes()
		if err != nil {
			return false
		}
		for _, i := range idx {
			if foldName(i.Name) == foldName(name) {
				return true
			}
		}
	case "TRIGGER":
		tr, err := db.temp.Triggers()
		if err != nil {
			return false
		}
		for _, t := range tr {
			if foldName(t.Name) == foldName(name) {
				return true
			}
		}
	}
	return false
}

func dropObjectName(stmt string) (kind, name string, ok bool) {
	s := strings.TrimSpace(stmt)
	if !hasWordAt(s, 0, "DROP") {
		return "", "", false
	}
	i := skipSpace(s, len("DROP"))
	for _, k := range []string{"TABLE", "VIEW", "INDEX", "TRIGGER"} {
		if hasWordAt(s, i, k) {
			kind = k
			i = skipSpace(s, i+len(k))
			break
		}
	}
	if kind == "" {
		return "", "", false
	}
	if hasWordAt(s, i, "IF") {
		i = skipSpace(s, i+2)
		if !hasWordAt(s, i, "EXISTS") {
			return "", "", false
		}
		i = skipSpace(s, i+len("EXISTS"))
	}
	name, _, err := scanName(s, i)
	if err != nil {
		return "", "", false
	}
	return kind, name, true
}

func dmlTargetName(stmt string) (string, bool) {
	s := strings.TrimSpace(stmt)
	i := 0
	switch {
	case hasWordAt(s, 0, "INSERT"):
		i = skipSpace(s, len("INSERT"))
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			i = skipSpace(s, i)
		}
		if !hasWordAt(s, i, "INTO") {
			return "", false
		}
		i = skipSpace(s, i+len("INTO"))
	case hasWordAt(s, 0, "UPDATE"):
		i = skipSpace(s, len("UPDATE"))
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			i = skipSpace(s, i)
		}
	case hasWordAt(s, 0, "DELETE"):
		i = skipSpace(s, len("DELETE"))
		if !hasWordAt(s, i, "FROM") {
			return "", false
		}
		i = skipSpace(s, i+len("FROM"))
	case hasWordAt(s, 0, "DROP"):
		i = skipSpace(s, len("DROP"))
		if hasWordAt(s, i, "TABLE") {
			i = skipSpace(s, i+len("TABLE"))
			if hasWordAt(s, i, "IF") {
				i = skipSpace(s, i+2)
				if !hasWordAt(s, i, "EXISTS") {
					return "", false
				}
				i = skipSpace(s, i+len("EXISTS"))
			}
		} else {
			return "", false
		}
	case hasWordAt(s, 0, "ALTER"):
		i = skipSpace(s, len("ALTER"))
		if !hasWordAt(s, i, "TABLE") {
			return "", false
		}
		i = skipSpace(s, i+len("TABLE"))
	case hasWordAt(s, 0, "CREATE"):
		i = skipSpace(s, len("CREATE"))
		if hasWordAt(s, i, "INDEX") || hasWordAt(s, i, "TRIGGER") {
			if hasWordAt(s, i, "INDEX") {
				i = skipSpace(s, i+len("INDEX"))
			} else {
				i = skipSpace(s, i+len("TRIGGER"))
			}
			if hasWordAt(s, i, "IF") {
				i = skipSpace(s, i+2)
				if !hasWordAt(s, i, "NOT") {
					return "", false
				}
				i = skipSpace(s, i+len("NOT"))
				if !hasWordAt(s, i, "EXISTS") {
					return "", false
				}
				i = skipSpace(s, i+len("EXISTS"))
			}
			_, i, _ = scanName(s, i)
			i = skipSpace(s, i)
			if hasWordAt(s, i, "ON") {
				i = skipSpace(s, i+len("ON"))
			} else {
				return "", false
			}
		} else {
			return "", false
		}
	default:
		return "", false
	}
	name, _, err := scanName(s, i)
	if err != nil || strings.Contains(name, ".") {
		return "", false
	}
	return name, true
}
