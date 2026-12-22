package sqlite

// Writing pages through sqlite_dbpage, the way the C library's dbpage virtual
// table allows a page image to be replaced. It is the tool for repairing a
// database whose b-tree the engine refuses to read: the caller supplies a whole
// page and the engine records it in the current write transaction.

import (
	"fmt"
	"strings"
)

// WritePageImage replaces one page of the database with the bytes given. The
// page must exist and the image must be exactly one page long. The write is
// transactional: it lands with the commit, so a rolled back transaction leaves
// the file unchanged.
func (db *DB) WritePageImage(pgno uint32, data []byte) error {
	if db == nil {
		return fmt.Errorf("no database")
	}
	if !db.writable {
		return fmt.Errorf("%w: database is read only", ErrReadOnly)
	}
	ps := uint32(db.pageSize)
	if ps == 0 {
		return fmt.Errorf("%w: database has no page size", ErrCorrupt)
	}
	if pgno == 0 {
		return fmt.Errorf("%w: page 0 does not exist", ErrCorrupt)
	}
	if uint32(len(data)) != ps {
		return fmt.Errorf("%w: page %d is %d bytes, the page size is %d", ErrConstraint, pgno, len(data), ps)
	}
	count := db.hdr.PageCount
	if count == 0 {
		count = uint32(db.filePages)
	}
	if pgno > count {
		return fmt.Errorf("%w: page %d is past the %d page database", ErrCorrupt, pgno, count)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.writePageImage(pgno, data); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// writePageImage is the write transaction half of WritePageImage.
func (t *Tx) writePageImage(pgno uint32, data []byte) error {
	if t.done {
		return ErrDone
	}
	if pgno < 1 || int(pgno) > t.w.db.filePages {
		return fmt.Errorf("%w: page %d outside a %d page file", ErrCorrupt, pgno, t.w.db.filePages)
	}
	if _, err := t.w.mutate(pgno); err != nil {
		return err
	}
	p := t.w.pages[pgno]
	copy(p, data)
	// The parsed forms of the page no longer describe it.
	delete(t.w.parsed, pgno)
	delete(t.w.parsedIndex, pgno)
	t.w.dirty[pgno] = true
	return nil
}

// updateDBPage runs "UPDATE sqlite_dbpage SET data = <literal> WHERE pgno = <n>",
// the statement the C library's dbpage table accepts for a page repair. It
// reports false for any other statement.
func (db *DB) updateDBPage(stmt string) (bool, error) {
	if !hasWordAt(stmt, skipSpace(stmt, 0), "UPDATE") {
		return false, nil
	}
	i := skipSpace(stmt, len("UPDATE"))
	name, i, err := scanName(stmt, i)
	if err != nil || !strings.EqualFold(name, "sqlite_dbpage") {
		return false, nil
	}
	i = skipSpace(stmt, i)
	if !hasWordAt(stmt, i, "SET") {
		return false, nil
	}
	i = skipSpace(stmt, i+len("SET"))
	col, i, err := scanName(stmt, i)
	if err != nil || !strings.EqualFold(col, "data") {
		return false, fmt.Errorf("%w: sqlite_dbpage can only set data", ErrSyntax)
	}
	i = skipSpace(stmt, i)
	if i >= len(stmt) || stmt[i] != '=' {
		return false, fmt.Errorf("%w: sqlite_dbpage needs data = ...", ErrSyntax)
	}
	i = skipSpace(stmt, i+1)
	// The value runs to a WHERE that starts a new clause.
	rest := stmt[i:]
	whereAt := findTopLevelWord(rest, "WHERE")
	if whereAt < 0 {
		return false, fmt.Errorf("%w: sqlite_dbpage needs a pgno", ErrSyntax)
	}
	valText := strings.TrimSpace(rest[:whereAt])
	where := strings.TrimSpace(rest[whereAt+len("WHERE"):])
	pgnoAt := findTopLevelWord(where, "pgno")
	if pgnoAt != 0 {
		return false, fmt.Errorf("%w: sqlite_dbpage needs WHERE pgno = ...", ErrSyntax)
	}
	eq := skipSpace(where, len("pgno"))
	if eq >= len(where) || where[eq] != '=' {
		return false, fmt.Errorf("%w: sqlite_dbpage needs WHERE pgno = ...", ErrSyntax)
	}
	pgText := strings.TrimSpace(where[eq+1:])
	pgExpr, err := parseExprText(pgText)
	if err != nil {
		return false, err
	}
	pgVal, err := pgExpr.eval(0, nil)
	if err != nil {
		return false, err
	}
	pgno, err := valueInt(pgVal)
	if err != nil {
		return false, fmt.Errorf("%w: sqlite_dbpage pgno must be an integer", ErrSyntax)
	}
	valExpr, err := parseExprText(valText)
	if err != nil {
		return false, err
	}
	val, err := valExpr.eval(0, nil)
	if err != nil {
		return false, err
	}
	if val.Kind != KindBlob {
		return false, fmt.Errorf("%w: sqlite_dbpage data must be a blob", ErrSyntax)
	}
	if err := db.WritePageImage(uint32(pgno), val.Bytes); err != nil {
		return true, err
	}
	return true, nil
}

// findTopLevelWord returns the offset of word in s, ignoring parentheses,
// strings and quoted names, or -1.
func findTopLevelWord(s, word string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for i < len(s) && s[i] != q {
				i++
			}
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && hasWordAt(s, i, word) {
				return i
			}
		}
	}
	return -1
}
