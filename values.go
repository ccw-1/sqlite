package sqlite

import (
	"fmt"
	"strings"
)

func queryValuesSQL(sql string) (*Rows, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "VALUES") {
		return nil, fmt.Errorf("%w: expected VALUES", ErrSyntax)
	}
	i := skipSpace(s, len("VALUES"))
	var data [][]Value
	cols := 0
	for {
		if i >= len(s) || s[i] != '(' {
			return nil, fmt.Errorf("%w: expected ( in VALUES", ErrSyntax)
		}
		end, ok := matchingParen(s, i)
		if !ok {
			return nil, fmt.Errorf("%w: unterminated VALUES row", ErrSyntax)
		}
		body := strings.TrimSpace(s[i+1 : end])
		var row []Value
		if body != "" {
			for _, part := range splitTopLevel(body) {
				e, err := parseExprText(part)
				if err != nil {
					return nil, err
				}
				v, err := e.eval(0, nil)
				if err != nil {
					return nil, err
				}
				row = append(row, v)
			}
		}
		if len(data) == 0 {
			cols = len(row)
		} else if len(row) != cols {
			return nil, fmt.Errorf("%w: VALUES rows have different column counts", ErrConstraint)
		}
		data = append(data, row)
		i = skipSpace(s, end+1)
		if i < len(s) && s[i] == ',' {
			i = skipSpace(s, i+1)
			continue
		}
		break
	}
	if i < len(s) && s[i] != ';' {
		return nil, fmt.Errorf("%w: trailing tokens after VALUES", ErrSyntax)
	}
	names := make([]string, cols)
	for i := range names {
		names[i] = fmt.Sprintf("column%d", i+1)
	}
	return &Rows{cols: names, data: data}, nil
}
