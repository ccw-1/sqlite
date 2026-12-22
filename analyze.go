package sqlite

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

func parseAnalyze(sql string) (string, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "ANALYZE") {
		return "", fmt.Errorf("%w: expected ANALYZE", ErrSyntax)
	}
	i := skipSpace(s, 8)
	if i >= len(s) || s[i] == ';' {
		return "", nil
	}
	name, next, err := scanName(s, i)
	if err != nil {
		return "", err
	}
	if next < len(s) && s[next] == '.' {
		second, _, err := scanName(s, skipSpace(s, next+1))
		if err != nil {
			return "", err
		}
		name += "." + second
	}
	return name, nil
}

func analyzeTempTarget(name string) (string, bool) {
	if strings.EqualFold(name, "temp") {
		return "", true
	}
	if strings.HasPrefix(foldName(name), "temp.") {
		return name[5:], true
	}
	return "", false
}

func (db *DB) Analyze(sql string) error {
	name, err := parseAnalyze(sql)
	if err != nil {
		return err
	}
	if target, ok := analyzeTempTarget(name); ok {
		if db.temp == nil {
			return nil
		}
		stmt := "ANALYZE"
		if target != "" {
			stmt += " " + target
		}
		return db.temp.Analyze(stmt)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.Analyze(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) Analyze(sql string) error {
	name, err := parseAnalyze(sql)
	if err != nil {
		return err
	}
	if target, ok := analyzeTempTarget(name); ok {
		if t.db == nil || t.db.temp == nil {
			return nil
		}
		stmt := "ANALYZE"
		if target != "" {
			stmt += " " + target
		}
		return t.db.temp.Analyze(stmt)
	}
	stat := t.tables[foldName("sqlite_stat1")]
	if stat == nil {
		if _, err := t.createTable("CREATE TABLE sqlite_stat1(tbl,idx,stat)"); err != nil {
			return err
		}
		stat = t.tables[foldName("sqlite_stat1")]
	}
	var targets []*Table
	onlyIndex := ""
	if name == "" {
		for _, tab := range t.tables {
			if foldName(tab.Name) != foldName("sqlite_stat1") && !tab.Virtual && !tab.Shadow {
				targets = append(targets, tab)
			}
		}
	} else if tab := t.tables[foldName(name)]; tab != nil {
		targets = append(targets, tab)
	} else {
		for _, idx := range t.indexesAll {
			if foldName(idx.Name) == foldName(name) {
				if tab := t.tables[foldName(idx.Table)]; tab != nil {
					targets = append(targets, tab)
				}
				break
			}
		}
		if len(targets) == 0 {
			return fmt.Errorf("%w: %s", ErrNoTable, name)
		}
	}
	for _, tab := range targets {
		if err := t.analyzeTable(stat, tab, onlyIndex); err != nil {
			return err
		}
	}
	t.w.hdr.SchemaCookie++
	return nil
}

func (t *Tx) analyzeTable(stat, tab *Table, only string) error {
	// Replace the previous rows for this table.
	var old []int64
	_ = t.w.scanTable(stat, func(id int64, vals []Value) error {
		if len(vals) > 0 && vals[0].Text(EncUTF8) == tab.Name {
			old = append(old, id)
		}
		return nil
	})
	for _, id := range old {
		if err := t.delete("sqlite_stat1", id); err != nil {
			return err
		}
	}
	limit := t.db.pragmaIntValue("analysis_limit")
	rows := int64(0)
	type counts struct {
		idx   *Index
		seen  map[string]bool
		order int
	}
	var indexes []*counts
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if only != "" && foldName(idx.Name) != foldName(only) {
			continue
		}
		indexes = append(indexes, &counts{idx: idx, seen: make(map[string]bool)})
	}
	scan := func(rowid int64, vals []Value) error {
		rows++
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals = append([]Value(nil), vals...)
			vals[tab.RowidAlias] = Int(rowid)
		}
		if limit > 0 {
			return nil
		}
		for _, c := range indexes {
			ok, err := c.idx.matches(tab, rowid, vals)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			key := c.idx.keyValues(tab, rowid, vals)
			if len(key) > len(c.idx.cols) {
				key = key[:len(c.idx.cols)]
			}
			c.seen[string(encodeRecord(key))] = true
		}
		return nil
	}
	if tab.WithoutRowid {
		err := t.w.scanWithoutRowidWrite(tab, func(vals []Value) error { return scan(0, vals) })
		if err != nil {
			return err
		}
	} else if err := t.w.scanTable(tab, scan); err != nil {
		return err
	}
	if len(indexes) == 0 {
		if _, err := t.Insert("sqlite_stat1", Text(tab.Name), Null(), Text(strconv.FormatInt(rows, 10))); err != nil {
			return err
		}
	}
	for _, c := range indexes {
		sampled, total, counts, skipped, err := t.analyzeIndexSample(c.idx, limit)
		if err != nil {
			return err
		}
		if len(counts) == 0 {
			counts = []int64{1}
		}
		used := total
		if !skipped && limit > 0 {
			used = sampled
		}
		var b strings.Builder
		b.WriteString(strconv.FormatInt(used, 10))
		for _, distinct := range counts {
			if distinct == 0 {
				distinct = 1
			}
			avg := (sampled + distinct - 1) / distinct
			if limit != 1 && avg == 2 && sampled*10 <= distinct*11 {
				avg = 1
			}
			b.WriteByte(' ')
			b.WriteString(strconv.FormatInt(avg, 10))
		}
		if _, err := t.Insert("sqlite_stat1", Text(tab.Name), Text(c.idx.Name), Text(b.String())); err != nil {
			return err
		}
	}
	return nil
}

func (t *Tx) analyzeIndexSample(idx *Index, limit int64) (sampled, total int64, counts []int64, skipped bool, err error) {
	cur, err := t.db.NewIndexCursor(idx.RootPage)
	if err != nil {
		return 0, 0, nil, false, err
	}
	n := len(idx.cols)
	if n == 0 {
		return 0, 0, []int64{1}, false, nil
	}
	var prev []Value
	counts = make([]int64, n)
	var skip int64
	var skipValue Value
	mode := 0 // 1: skip rest of this first-column group, 2: skip one next row
	for {
		payload, e := cur.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return 0, 0, nil, false, e
		}
		vals, e := DecodeRecord(payload)
		if e != nil {
			return 0, 0, nil, false, e
		}
		total++
		if len(vals) < n {
			continue
		}
		if mode == 1 {
			if len(vals) > 0 && compareIndexValue(vals[0], skipValue, collAt(idx.Collations, 0)) == 0 {
				continue
			}
			mode = 2
			continue
		}
		if mode == 2 {
			mode = 0
			continue
		}
		sampled++
		if prev == nil {
			for i := range counts {
				counts[i] = 1
			}
			prev = append([]Value(nil), vals[:n]...)
			continue
		}
		first := -1
		for i := 0; i < n; i++ {
			if compareIndexValue(vals[i], prev[i], collAt(idx.Collations, i)) != 0 {
				first = i
				break
			}
		}
		if first >= 0 {
			for i := first; i < n; i++ {
				counts[i]++
			}
			copy(prev, vals[:n])
		}
		if limit > 0 && sampled > limit*(skip+1) {
			skip++
			skipped = true
			if len(vals) > 0 {
				skipValue = vals[0]
				mode = 1
			}
		}
	}
	return sampled, total, counts, skipped, nil
}

// Optimize runs ANALYZE for tables with indexes that have no sqlite_stat1
// entry yet. It is the write side of PRAGMA optimize.
func (db *DB) Optimize() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	have := make(map[string]bool)
	if stat := tx.tables[foldName("sqlite_stat1")]; stat != nil {
		_ = tx.w.scanTable(stat, func(id int64, vals []Value) error {
			if len(vals) >= 2 && vals[1].Kind != KindNull {
				have[foldName(vals[1].Text(EncUTF8))] = true
			}
			return nil
		})
	}
	var targets []*Table
	for _, tab := range tx.tables {
		if foldName(tab.Name) == foldName("sqlite_stat1") || tab.Virtual {
			continue
		}
		indexes := tx.indexesByTable[foldName(tab.Name)]
		if len(indexes) == 0 {
			continue
		}
		for _, idx := range indexes {
			if !have[foldName(idx.Name)] {
				targets = append(targets, tab)
				break
			}
		}
	}
	for _, tab := range targets {
		if err := tx.Analyze("ANALYZE " + quoteIdent(tab.Name)); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}
