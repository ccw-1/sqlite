package sqlite

import (
	"encoding/binary"
	"fmt"
)

type dbstatOwner struct {
	name     string
	path     string
	overflow bool
}

func (db *DB) dbstatRelation() ([]string, [][]Value, error) {
	// One read lock for the whole walk: db.Page locks and copies per page, and
	// the walk visits every page of every table and index.
	lease1, err := db.readLock()
	if err != nil {
		return nil, nil, err
	}
	defer db.readUnlock(lease1)
	names := []string{"name", "path", "pageno", "pagetype", "ncell", "payload", "unused", "mx_payload", "pgoffset", "pgsize"}
	owners := make(map[uint32]dbstatOwner)
	seen := make(map[uint32]bool)
	owners[1] = dbstatOwner{name: "sqlite_schema", path: "/"}
	seen[1] = true
	tables, err := db.Tables()
	if err != nil {
		return nil, nil, err
	}
	for _, tab := range tables {
		if tab.RootPage != 0 && !tab.Virtual {
			if err := db.dbstatWalk(tab.RootPage, tab.Name, "/", owners, seen); err != nil {
				return nil, nil, err
			}
		}
	}
	indexes, err := db.Indexes()
	if err != nil {
		return nil, nil, err
	}
	for _, idx := range indexes {
		if idx.RootPage != 0 && idx.Supported {
			if err := db.dbstatWalk(idx.RootPage, idx.Name, "/", owners, seen); err != nil {
				return nil, nil, err
			}
		}
	}
	n := db.hdr.PageCount
	if n == 0 {
		n = uint32(db.filePages)
	}
	rows := make([][]Value, 0, n)
	for pgno := uint32(1); pgno <= n; pgno++ {
		p, err := db.pageView(pgno)
		if err != nil {
			return nil, nil, err
		}
		own := owners[pgno]
		name, path := own.name, own.path
		if own.overflow {
			rows = append(rows, []Value{Text(name), Text(path), Int(int64(pgno)), Text("overflow"), Int(0), Int(int64(len(p) - 4)), Int(0), Int(0), Int(int64(pgno-1) * int64(len(p))), Int(int64(len(p)))})
			continue
		}
		ph, err := parsePageHeader(p, pgno)
		if err != nil {
			rows = append(rows, []Value{Text(name), Text(path), Int(int64(pgno)), Text("freelist"), Int(0), Int(0), Int(int64(len(p))), Int(0), Int(int64(pgno-1) * int64(len(p))), Int(int64(len(p)))})
			continue
		}
		payload, mx := db.dbstatPayload(p, ph)
		usedHeader := ph.hdrOff + 8 + 2*ph.nCells
		if ph.typ.isInterior() {
			usedHeader += 4
		}
		unused := ph.contentStart - usedHeader + int(p[ph.hdrOff+7])
		if unused < 0 {
			unused = 0
		}
		typ := "leaf"
		if ph.typ.isInterior() {
			typ = "internal"
		}
		rows = append(rows, []Value{
			Text(name), Text(path), Int(int64(pgno)), Text(typ), Int(int64(ph.nCells)),
			Int(int64(payload)), Int(int64(unused)), Int(int64(mx)),
			Int(int64(pgno-1) * int64(len(p))), Int(int64(len(p))),
		})
	}
	return names, rows, nil
}

func (db *DB) dbstatPayload(page []byte, ph pageHeader) (sum, max int) {
	for i := 0; i < ph.nCells; i++ {
		off, err := cellOffset(page, ph, i)
		if err != nil {
			continue
		}
		if ph.typ == pageInteriorTable {
			continue
		}
		if ph.typ == pageInteriorIndex {
			off += 4
		}
		if off >= len(page) {
			continue
		}
		n, _, ok := decodeVarint(page[off:])
		if !ok {
			continue
		}
		local := db.dbstatLocalPayload(int(n), ph.typ)
		sum += local
		if int(n) > max {
			max = int(n)
		}
	}
	return
}

func (db *DB) dbstatWalk(pgno uint32, name, path string, owners map[uint32]dbstatOwner, seen map[uint32]bool) error {
	if pgno == 0 || seen[pgno] {
		return nil
	}
	seen[pgno] = true
	owners[pgno] = dbstatOwner{name: name, path: path}
	page, err := db.pageView(pgno)
	if err != nil {
		return err
	}
	ph, err := parsePageHeader(page, pgno)
	if err != nil {
		return nil
	}
	if ph.typ == pageLeafTable || ph.typ == pageLeafIndex {
		for i := 0; i < ph.nCells; i++ {
			if err := db.dbstatOverflow(page, ph, i, name, path, owners, seen); err != nil {
				return err
			}
		}
		return nil
	}
	if !ph.typ.isInterior() {
		return nil
	}
	for i := 0; i < ph.nCells; i++ {
		off, err := cellOffset(page, ph, i)
		if err != nil || off+4 > len(page) {
			continue
		}
		child := binary.BigEndian.Uint32(page[off:])
		if err := db.dbstatWalk(child, name, path+fmt.Sprintf("%03x/", i), owners, seen); err != nil {
			return err
		}
	}
	if ph.rightChild != 0 {
		if err := db.dbstatWalk(ph.rightChild, name, path+fmt.Sprintf("%03x/", ph.nCells), owners, seen); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) dbstatOverflow(page []byte, ph pageHeader, i int, name, path string, owners map[uint32]dbstatOwner, seen map[uint32]bool) error {
	off, err := cellOffset(page, ph, i)
	if err != nil || off >= len(page) {
		return nil
	}
	n, n1, ok := decodeVarint(page[off:])
	if !ok {
		return nil
	}
	off += n1
	if ph.typ == pageLeafTable {
		_, n2, ok := decodeVarint(page[off:])
		if !ok {
			return nil
		}
		off += n2
	}
	local := db.localPayloadSize(int(n), ph.typ == pageLeafTable || ph.typ == pageInteriorTable)
	if local >= int(n) || off+local+4 > len(page) {
		return nil
	}
	next := binary.BigEndian.Uint32(page[off+local:])
	seq := 0
	for next != 0 && !seen[next] {
		owners[next] = dbstatOwner{name: name, path: path + fmt.Sprintf("%03x+%06x", i, seq), overflow: true}
		seen[next] = true
		p, err := db.pageView(next)
		if err != nil || len(p) < 4 {
			return err
		}
		next = binary.BigEndian.Uint32(p)
		seq++
	}
	return nil
}

func (db *DB) dbstatLocalPayload(n int, typ pageType) int {
	table := typ == pageLeafTable || typ == pageInteriorTable
	if n <= db.localPayloadSize(n, table) {
		return n
	}
	return db.localPayloadSize(n, table)
}
