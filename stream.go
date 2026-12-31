package sqlite

import (
	"io"
	"strings"
)

// rowStream reads a single-table SELECT one row at a time for QueryStream. The
// database read lock is held until the rows are drained or closed, so a writer
// on the same connection waits; that is the price of not materialising the
// result, and it is why QueryStream is opt-in.
type rowStream struct {
	tab *Table
	q   *selectQuery
	cur *TableCursor
	// rc is the pinned read generation the stream walks, when it has one: a stream on this
	// handle can then keep reading while a writer commits, because the pages the commit
	// overwrites are recorded in the generation pinned here.
	rc *readCtx
	// shmMark is the read mark a WAL stream holds in a C library's -shm region, so a
	// checkpointer in another process cannot backfill or remove the frames the stream
	// still reads. It is nil when there is no usable region.
	shmMark *shmReadMark
	// shmLock owns the descriptor behind shmMark. The mark goes through the path's one
	// wal-index descriptor: closing a second descriptor would drop the record locks the
	// process holds through the first, including a writer's.
	shmLock *pathLock
	items   []qexpr
	buf     []Value
	out     []Value
	direct  bool
	offset  int
	limit   int // rows left to return, -1 for no limit
	done    bool
	unlock  func()
}

// streamableQuery reports whether q is a plain single-table scan that can be
// read lazily.
func streamableQuery(q *selectQuery, tab *Table) bool {
	if tab == nil || tab.RootPage == 0 || tab.WithoutRowid || tab.Module != "" {
		return false
	}
	if len(q.from) != 1 || len(q.corr) > 0 || len(q.order) > 0 || len(q.group) > 0 ||
		q.having != nil || q.distinct || q.count || q.reverse || q.hasWindow() ||
		q.hasAggregate() || len(q.items) == 0 {
		return false
	}
	return true
}

// newRowStream starts the stream; unlock releases the read lock the caller took.
func newRowStream(db *DB, q *selectQuery, tab *Table, unlock func()) (*Rows, error) {
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return nil, err
	}
	st := &rowStream{tab: tab, q: q, cur: cur, unlock: unlock}
	st.items = make([]qexpr, len(q.items))
	for i, it := range q.items {
		st.items[i] = it.expr
	}
	st.direct = len(q.items) == len(tab.Columns)
	if st.direct {
		for i, e := range st.items {
			c, ok := e.(*qcol)
			if !ok || c.idx != i || c.table != "" && !strings.EqualFold(c.table, tab.Name) {
				st.direct = false
				break
			}
		}
	}
	st.offset = q.offset
	st.limit = -1
	if q.limit >= 0 {
		st.limit = q.limit
	}
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	return &Rows{cols: cols, stream: st}, nil
}

// next returns the next projected row.
func (st *rowStream) next() ([]Value, bool, error) {
	if st.done {
		return nil, false, nil
	}
	for {
		rowid, payload, err := st.cur.Next()
		if err == io.EOF {
			st.finish()
			return nil, false, nil
		}
		if err != nil {
			st.finish()
			return nil, false, err
		}
		vals, err := DecodeRecordInto(st.buf, payload)
		if err != nil {
			st.finish()
			return nil, false, err
		}
		st.buf = vals[:0]
		if st.tab.RowidAlias >= 0 && st.tab.RowidAlias < len(vals) {
			vals[st.tab.RowidAlias] = Int(rowid)
		}
		if st.q.where != nil {
			ok, err := st.q.where.eval(rowid, vals)
			if err != nil {
				st.finish()
				return nil, false, err
			}
			if !truth(ok) {
				continue
			}
		}
		if st.offset > 0 {
			st.offset--
			continue
		}
		if st.limit == 0 {
			st.finish()
			return nil, false, nil
		}
		if st.direct && len(vals) == len(st.items) {
			st.out = vals
		} else {
			if cap(st.out) < len(st.items) {
				st.out = make([]Value, len(st.items))
			}
			out := st.out[:len(st.items)]
			for i, e := range st.items {
				v, err := e.eval(rowid, vals)
				if err != nil {
					st.finish()
					return nil, false, err
				}
				out[i] = v
			}
			st.out = out
		}
		if st.limit > 0 {
			st.limit--
		}
		return st.out, true, nil
	}
}

// finish releases the cursor's lock once.
func (st *rowStream) finish() {
	if st.done {
		return
	}
	st.done = true
	st.buf = nil
	st.out = nil
	if st.shmMark != nil {
		st.shmLock.releaseSHMRead(st.shmMark)
		st.shmMark = nil
		st.shmLock = nil
	}
	if st.unlock != nil {
		st.unlock()
		st.unlock = nil
	}
}

// QueryStream runs a SELECT and returns its rows lazily: a plain single-table
// scan is read from the table cursor as the caller iterates, instead of
// materialising the whole result. It holds the database read lock until the rows
// are drained or closed, so a write on the same database fails (or waits for
// busy_timeout) while a result set is open; close the rows before writing.
//
// QueryStream falls back to Query for anything it cannot stream (joins, sorting,
// grouping, aggregates, WITHOUT ROWID tables, virtual tables), and then the
// result is materialised and the lock is released before the call returns.
func (db *DB) QueryStream(query string, args ...any) (*Rows, error) {
	sel, tab, ok, err := db.streamPlan(query, args)
	if err != nil {
		return nil, err
	}
	if !ok {
		return db.Query(query, args...)
	}
	// A stream reads pages for as long as the caller keeps it open. In WAL mode a
	// private read-only handle gives a real snapshot, so the stream neither holds
	// the read lock nor blocks a writer on this connection. Anywhere else the
	// stream keeps the read lock as before.
	//
	// A pinned page generation cannot replace either: "this handle is the only opener of
	// the path" is a fact about this process, and another process can truncate the
	// write-ahead log under a stream that no longer holds a file lock, which is what the
	// snapshot's file stamp detects (TestSnapshotLostWhenLogTruncated). The pin is what a
	// scan inside one statement uses.
	if rows, ok := db.streamSnapshot(query, args); ok {
		return rows, nil
	}
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	rows, err := newRowStream(db, sel, tab, func() { db.readUnlock(lease1) })
	if err != nil {
		db.readUnlock(lease1)
		return nil, err
	}
	return rows, nil
}

// snapshotWarmBytes bounds how much of the parent's cached page images a snapshot
// starts with.
const snapshotWarmBytes = 1 << 20

// streamSnapshot starts the stream on a private read-only handle when the file
// uses a write-ahead log and no write transaction is open on this connection.
// The handle holds the store's reader registration, so a checkpoint waits for the
// stream to finish, and its page map is adopted once, which makes the snapshot
// stable.
func (db *DB) streamSnapshot(query string, args []any) (*Rows, bool) {
	if db.wal == nil || db.path == "" || db.tx != nil || db.sqlTx != nil || !db.writable {
		return nil, false
	}
	// The snapshot is registered on the path so a checkpoint or a VACUUM waits for
	// it: a commit only appends to the log, but those two rewrite the main file.
	release := func() {}
	if db.pathLock != nil {
		release = db.pathLock.addSnapshot()
	}
	rd, err := OpenReadOnly(db.path)
	if err != nil {
		release()
		return nil, false
	}
	// Record the file's stamp so a checkpoint from another process, which this
	// process cannot hold off, is reported instead of mixing two states.
	if st, ok := fileSnapStamp(rd.f); ok {
		rd.snapStamp = &st
	}
	// The snapshot starts with the pages its parent already has: they are immutable
	// and both handles are at the same committed state, which saves reading them
	// from the file again.
	warm := snapshotWarmBytes / rd.pageSize
	if warm < 16 {
		warm = 16
	}
	db.cache.copyInto(rd.cache, warm)
	sel, tab, ok, err := rd.streamPlan(query, args)
	if err != nil || !ok {
		rd.Close()
		release()
		return nil, false
	}
	rows, err := newRowStream(rd, sel, tab, func() {
		rd.Close()
		release()
	})
	if err != nil {
		rd.Close()
		release()
		return nil, false
	}
	// A C library may keep a wal-index beside the database. Holding one of its read marks for
	// the life of the stream stops a checkpointer in another process from removing the frames
	// this stream still reads. A missing or unusable region leaves the stream on the existing
	// file-stamp protection.
	if rd.wal != nil && rd.pathLock != nil {
		frames := uint32((rd.wal.end - 32) / int64(24+rd.pageSize))
		if mark, err := rd.pathLock.acquireSHMRead(db.path, frames); err == nil {
			rows.stream.shmMark = mark
			rows.stream.shmLock = rd.pathLock
		}
	}
	return rows, true
}

// streamPlan parses the query and reports whether it can be streamed, along with
// the select and the table. Anything unusual reports ok=false so the caller falls
// back to the materialising path.
func (db *DB) streamPlan(query string, args []any) (*selectQuery, *Table, bool, error) {
	trimmed := strings.TrimSpace(query)
	if !hasWordAt(trimmed, 0, "SELECT") {
		return nil, nil, false, nil
	}
	if hasWordAt(trimmed, 0, "WITH") || hasWordAt(trimmed, 0, "VALUES") || hasWordAt(trimmed, 0, "PRAGMA") {
		return nil, nil, false, nil
	}
	if _, _, ok := splitTopLevelCompound(trimmed); ok {
		return nil, nil, false, nil
	}
	bound, err := bindArgs(trimmed, args)
	if err != nil {
		return nil, nil, false, err
	}
	q, err := db.cachedSelect(bound)
	if err != nil {
		return nil, nil, false, err
	}
	applyQueryLikeCase(q, db.pragmaIntValue("case_sensitive_like") != 0)
	applyQueryDB(q, db)
	q.fullColumnNames = db.pragmaIntValue("full_column_names") != 0
	q.shortColumnNames = db.pragmaIntValue("short_column_names") != 0
	if len(q.from) != 1 {
		return nil, nil, false, nil
	}
	lease2, err := db.readLock()
	if err != nil {
		return nil, nil, false, err
	}
	ts, err := db.loadFrom(q)
	if err != nil {
		db.readUnlock(lease2)
		return nil, nil, false, err
	}
	err = q.resolveJoin(ts)
	db.readUnlock(lease2)
	if err != nil || len(ts) != 1 || ts[0].tab == nil {
		return nil, nil, false, nil
	}
	if !streamableQuery(q, ts[0].tab) {
		return nil, nil, false, nil
	}
	return q, ts[0].tab, true, nil
}
