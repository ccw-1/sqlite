package sqlite

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

type upsertSpec struct {
	doNothing bool
	set       string
	where     string
}

func splitInsertUpsert(sql string) (string, *upsertSpec, error) {
	s := strings.TrimSpace(sql)
	i := 0
	for i < len(s) {
		if hasWordAt(s, i, "ON") && hasWordAt(s, skipSpace(s, i+2), "CONFLICT") {
			insert := strings.TrimSpace(s[:i])
			spec, err := parseUpsert(strings.TrimSpace(s[i:]))
			return insert, spec, err
		}
		i++
	}
	return s, nil, nil
}

func parseUpsert(s string) (*upsertSpec, error) {
	i := skipSpace(s, 0)
	if !hasWordAt(s, i, "ON") {
		return nil, fmt.Errorf("%w: expected ON", ErrSyntax)
	}
	i = skipSpace(s, i+2)
	if !hasWordAt(s, i, "CONFLICT") {
		return nil, fmt.Errorf("%w: expected CONFLICT", ErrSyntax)
	}
	i = skipSpace(s, i+8)
	if i < len(s) && s[i] == '(' {
		_, next, err := scanParen(s, i)
		if err != nil {
			return nil, err
		}
		i = skipSpace(s, next)
	}
	if hasWordAt(s, i, "WHERE") {
		// Conflict target WHERE is accepted but not used for planning.
		i = len(s)
		return &upsertSpec{doNothing: true}, nil
	}
	if !hasWordAt(s, i, "DO") {
		return nil, fmt.Errorf("%w: expected DO", ErrSyntax)
	}
	i = skipSpace(s, i+2)
	if hasWordAt(s, i, "NOTHING") {
		return &upsertSpec{doNothing: true}, nil
	}
	if !hasWordAt(s, i, "UPDATE") {
		return nil, fmt.Errorf("%w: expected UPDATE or NOTHING", ErrSyntax)
	}
	i = skipSpace(s, i+6)
	if !hasWordAt(s, i, "SET") {
		return nil, fmt.Errorf("%w: expected SET", ErrSyntax)
	}
	i = skipSpace(s, i+3)
	where := ""
	if w := findTopLevelKeyword(s[i:], "WHERE"); w >= 0 {
		where = strings.TrimSpace(s[i+w+5:])
		i += w
	}
	set := strings.TrimSpace(s[i:])
	if set == "" {
		return nil, fmt.Errorf("%w: empty upsert SET", ErrSyntax)
	}
	return &upsertSpec{set: set, where: where}, nil
}

// findWithoutRowidConflict locates the existing row whose primary key equals
// the key in vals. A WITHOUT ROWID table has no rowid, so the caller uses the
// returned key in an UPDATE ... WHERE clause.
func (t *Tx) findWithoutRowidConflict(tab *Table, vals []Value) ([]Value, bool, error) {
	key := withoutRowidKey(tab, vals)
	if len(key) != len(tab.PKOrder) {
		return nil, false, fmt.Errorf("%w: primary key for %s", ErrConstraint, tab.Name)
	}
	for _, v := range key {
		if v.Kind == KindNull {
			return nil, false, nil
		}
	}
	existing := t.mustScanWithoutRowid(tab, key)
	return key, existing != nil, nil
}

func (t *Tx) findInsertConflict(tab *Table, vals []Value) (int64, error) {
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) && vals[tab.RowidAlias].Kind == KindInt {
		id := vals[tab.RowidAlias].Int
		if _, ok, err := t.w.getRow(tab, id); err != nil {
			return 0, err
		} else if ok {
			return id, nil
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if !idx.Unique || len(idx.cols) == 0 {
			continue
		}
		ok, err := idx.matches(tab, 0, vals)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		key := idx.keyValues(tab, 0, vals)
		skip := false
		for _, v := range key[:len(idx.cols)] {
			if v.Kind == KindNull {
				skip = true
			}
		}
		if skip {
			continue
		}
		ids, err := t.w.indexConflictRowids(idx, key[:len(idx.cols)])
		if err != nil {
			return 0, err
		}
		if len(ids) > 0 {
			return ids[0], nil
		}
	}
	return 0, fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, tab.Name)
}

func (t *Tx) applyUpsert(tab *Table, vals []Value, spec *upsertSpec) error {
	if spec == nil || spec.doNothing {
		return nil
	}
	if tab.WithoutRowid {
		key, found, err := t.findWithoutRowidConflict(tab, vals)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, tab.Name)
		}
		set := substituteExcluded(spec.set, tab, vals)
		var where strings.Builder
		for i, name := range tab.PKOrder {
			if i > 0 {
				where.WriteString(" AND ")
			}
			ci := columnIndex(tab, name)
			lit := valueSQLLiteral(key[i])
			where.WriteString(quoteIdent(name) + " = " + lit)
			_ = ci
		}
		sql := "UPDATE " + quoteIdent(tab.Name) + " SET " + set + " WHERE " + where.String()
		if spec.where != "" {
			sql += " AND (" + substituteExcluded(spec.where, tab, vals) + ")"
		}
		_, err = t.execUpdate(sql, nil)
		return err
	}
	conflict, err := t.findInsertConflict(tab, vals)
	if err != nil {
		return err
	}
	set := substituteExcluded(spec.set, tab, vals)
	return func() error {
		sql := "UPDATE " + quoteIdent(tab.Name) + " SET " + set + " WHERE rowid = " + fmt.Sprint(conflict)
		if spec.where != "" {
			sql += " AND (" + substituteExcluded(spec.where, tab, vals) + ")"
		}
		_, err := t.execUpdate(sql, nil)
		return err
	}()
}

func substituteExcluded(s string, tab *Table, vals []Value) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			q := c
			close := q
			if q == '[' {
				close = ']'
			}
			j := i + 1
			for j < len(s) {
				if s[j] == close {
					if q != '[' && j+1 < len(s) && s[j+1] == close {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(s[i:j])
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 0x80) {
				j++
			}
			word := s[i:j]
			if strings.EqualFold(word, "excluded") {
				k := skipSpace(s, j)
				if k < len(s) && s[k] == '.' {
					k = skipSpace(s, k+1)
					n, next, err := scanName(s, k)
					if err == nil {
						ci := columnIndex(tab, n)
						if ci >= 0 && ci < len(vals) {
							b.WriteString(quoteValue(vals[ci]))
							i = next
							continue
						}
					}
				}
			}
			b.WriteString(word)
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// valueSQLLiteral renders a value as a SQL literal for a generated statement.
func valueSQLLiteral(v Value) string {
	switch v.Kind {
	case KindNull:
		return "NULL"
	case KindInt:
		return strconv.FormatInt(v.Int, 10)
	case KindFloat:
		return strconv.FormatFloat(v.Float, 'g', -1, 64)
	case KindText:
		return "'" + strings.ReplaceAll(string(v.Bytes), "'", "''") + "'"
	case KindBlob:
		return "X'" + hex.EncodeToString(v.Bytes) + "'"
	}
	return "NULL"
}
