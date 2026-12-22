package sqlite

import (
	"fmt"
	"strings"
)

func (db *DB) evalCorr(corr []corrSub, ts []joinTable, flat []Value) ([]Value, error) {
	return evalCorrWith(corr, ts, flat, func(sql string) (*Rows, error) { return db.query(sql) })
}

func (t *Tx) evalCorr(corr []corrSub, ts []joinTable, flat []Value) ([]Value, error) {
	return evalCorrWith(corr, ts, flat, func(sql string) (*Rows, error) { return t.Query(sql) })
}

func evalCorrWith(corr []corrSub, ts []joinTable, flat []Value, exec func(string) (*Rows, error)) ([]Value, error) {
	out := make([]Value, len(corr))
	for i, cs := range corr {
		inner, err := substituteOuterRefs(cs.sql, ts, flat)
		if err != nil {
			return nil, err
		}
		rows, err := exec(inner)
		if err != nil {
			return nil, err
		}
		switch cs.kind {
		case "exists":
			n := 0
			for rows.Next() {
				n++
				break
			}
			rows.Close()
			if n > 0 {
				out[i] = Int(1)
			} else {
				out[i] = Int(0)
			}
		case "in":
			var vals []Value
			for rows.Next() {
				r := rows.Values()
				if len(r) == 1 {
					vals = append(vals, r[0])
					continue
				}
				// A row value on the left compares each result row as a
				// tuple, encoded here as a record.
				vals = append(vals, Blob(encodeRecord(r)))
			}
			rows.Close()
			out[i] = Blob(encodeRecord(vals))
		case "scalar":
			if !rows.Next() {
				rows.Close()
				out[i] = Null()
				continue
			}
			if len(rows.Values()) != 1 {
				rows.Close()
				return nil, fmt.Errorf("%w: scalar subquery must return one column", ErrSyntax)
			}
			out[i] = rows.Values()[0]
			rows.Close()
		default:
			rows.Close()
			return nil, fmt.Errorf("%w: correlated subquery kind %s", ErrUnsupported, cs.kind)
		}
	}
	return out, nil
}

// substituteOuterRefs replaces qualified outer references in a correlated
// subquery with literals. Only alias.column and table.column forms are
// replaced; unqualified outer references are left to the inner query.
func substituteOuterRefs(sql string, ts []joinTable, flat []Value) (string, error) {
	var b strings.Builder
	for i := 0; i < len(sql); {
		c := sql[i]
		if c == '\'' || c == '"' || c == '`' {
			q := c
			j := i + 1
			for j < len(sql) {
				if sql[j] == q {
					if j+1 < len(sql) && sql[j+1] == q {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '[' {
			j := i + 1
			for j < len(sql) && sql[j] != ']' {
				j++
			}
			if j < len(sql) {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			j := i
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			j := i + 2
			for j+1 < len(sql) && !(sql[j] == '*' && sql[j+1] == '/') {
				j++
			}
			if j+1 < len(sql) {
				j += 2
			}
			b.WriteString(sql[i:j])
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i
			for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || sql[j] >= '0' && sql[j] <= '9' || sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
				j++
			}
			word := sql[i:j]
			k := skipSpace(sql, j)
			if k < len(sql) && sql[k] == '.' {
				col, next, err := scanName(sql, skipSpace(sql, k+1))
				if err != nil {
					return "", err
				}
				if jt := findJoinTable(ts, word); jt != nil {
					if isRowidName(col) {
						return "", fmt.Errorf("%w: correlated outer rowid", ErrUnsupported)
					}
					ci := joinColumnIndexAll(jt, col)
					if ci < 0 {
						return "", fmt.Errorf("%w: no such column: %s.%s", ErrNoTable, word, col)
					}
					idx := jt.offset + ci
					var v Value
					if idx < len(flat) {
						v = flat[idx]
					}
					b.WriteString(triggerLiteral(v))
					i = next
					continue
				}
				b.WriteString(word)
				b.WriteByte('.')
				b.WriteString(col)
				i = next
				continue
			}
			b.WriteString(word)
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}
