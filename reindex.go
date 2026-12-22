package sqlite

import (
	"fmt"
	"strings"
)

func parseReindex(sql string) (string, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "REINDEX") {
		return "", fmt.Errorf("%w: expected REINDEX", ErrSyntax)
	}
	i := skipSpace(s, 8)
	if i >= len(s) || s[i] == ';' {
		return "", nil
	}
	name, _, err := scanName(s, i)
	if err != nil {
		return "", err
	}
	return name, nil
}

func (db *DB) Reindex(sql string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.Reindex(sql); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) Reindex(sql string) error {
	name, err := parseReindex(sql)
	if err != nil {
		return err
	}
	var picked []*Index
	if name == "" {
		picked = append(picked, t.indexesAll...)
	} else {
		for _, idx := range t.indexesAll {
			if foldName(idx.Name) == foldName(name) {
				picked = append(picked, idx)
			}
		}
		if len(picked) == 0 {
			if tab := t.tables[foldName(name)]; tab != nil {
				picked = append(picked, t.indexesByTable[foldName(tab.Name)]...)
			}
		}
		if len(picked) == 0 {
			return fmt.Errorf("no such index or table: %s", name)
		}
	}
	for _, idx := range picked {
		tab := t.tables[foldName(idx.Table)]
		if tab == nil {
			continue
		}
		if tab.WithoutRowid {
			continue
		}
		if err := t.w.rebuildIndex(idx, tab); err != nil {
			return err
		}
	}
	t.w.hdr.SchemaCookie++
	return nil
}
