package sqlite

import "strings"

var masterColumns = []string{"type", "name", "tbl_name", "rootpage", "sql"}

func isMainSchemaName(name string) bool {
	return strings.EqualFold(name, "sqlite_master") || strings.EqualFold(name, "sqlite_schema")
}

func isTempSchemaName(name string) bool {
	return strings.EqualFold(name, "sqlite_temp_master") || strings.EqualFold(name, "sqlite_temp_schema")
}

func masterRelation(entries []Entry) ([]string, [][]Value) {
	rows := make([][]Value, 0, len(entries))
	for i, e := range entries {
		var sql Value
		if e.SQL == "" {
			sql = Null()
		} else {
			sql = Text(e.SQL)
		}
		rows = append(rows, []Value{Text(e.Type), Text(e.Name), Text(e.TblName), Int(int64(e.RootPage)), sql, Int(int64(i + 1))})
	}
	return append([]string(nil), masterColumns...), rows
}
