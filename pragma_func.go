package sqlite

import (
	"fmt"
	"strings"
)

func pragmaTableFunction(db *DB, name string, args []qexpr) ([]string, [][]Value, error) {
	if !strings.HasPrefix(name, "pragma_") {
		return nil, nil, fmt.Errorf("%w: table function %s", ErrNoTable, name)
	}
	base := strings.TrimPrefix(name, "pragma_")
	sql := "PRAGMA " + base
	if len(args) > 0 {
		v, err := args[0].eval(0, nil)
		if err != nil {
			return nil, nil, err
		}
		if v.Kind == KindNull {
			return []string{}, nil, nil
		}
		if v.Kind == KindText {
			sql += "(" + string(v.Bytes) + ")"
		} else {
			sql += "(" + quoteValue(v) + ")"
		}
	}
	r, err := db.pragmaRows(sql)
	if err != nil {
		return nil, nil, err
	}
	for i := range r.data {
		r.data[i] = append(r.data[i], Int(int64(i+1)))
	}
	return append([]string(nil), r.cols...), r.data, nil
}
