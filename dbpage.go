package sqlite

import "fmt"

func (db *DB) dbpageRelation() ([]string, [][]Value, error) {
	// One read lock for the whole scan; the page view is immutable, so the
	// blobs handed out stay valid.
	lease1, err := db.readLock()
	if err != nil {
		return nil, nil, err
	}
	defer db.readUnlock(lease1)
	names := []string{"pgno", "data"}
	n := db.hdr.PageCount
	if n == 0 {
		n = uint32(db.filePages)
	}
	rows := make([][]Value, 0, n)
	for pgno := uint32(1); pgno <= n; pgno++ {
		p, err := db.pageView(pgno)
		if err != nil {
			return nil, nil, fmt.Errorf("sqlite_dbpage page %d: %w", pgno, err)
		}
		rows = append(rows, []Value{Int(int64(pgno)), Blob(p)})
	}
	return names, rows, nil
}
