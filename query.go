package sqlite

import (
	"bytes"
	"container/heap"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Rows is a materialised query result. Next advances to the next row and
// Values returns the current values.
type Rows struct {
	cols   []string
	data   [][]Value
	i      int
	err    error
	closed bool
	// stream is set by QueryStream for a lazily read scan; cur is the row that
	// Values returns while the stream is in use.
	stream *rowStream
	cur    []Value
	// raw holds the encoded records of a plain scan, decoded one at a time as
	// the caller iterates: a record is a few dozen bytes without pointers, where
	// the decoded values are more than four times larger and make the garbage
	// collector scan every one of them.
	raw []rawRow
	// rawMaterialized marks a raw scan whose rows were projected into data
	// during the scan. raw holds a one-element marker for the raw-path tests.
	rawMaterialized bool
	arena           *byteArena
	items           []qexpr
	tab             *Table
	buf             []Value
	prog            *rawProgram
	progBuf         []Value
	exprVals        []Value
	direct          bool
}

// Columns returns the result column names.
func (r *Rows) Columns() []string { return r.cols }

// Next advances to the next row. It returns false at the end.
func (r *Rows) Next() bool {
	if r.closed {
		return false
	}
	if r.rawMaterialized {
		if r.i >= len(r.data) {
			r.i = len(r.data)
			return false
		}
		r.i++
		return true
	}
	if r.raw != nil {
		return r.nextRaw()
	}
	if r.stream != nil {
		v, ok, err := r.stream.next()
		if err != nil {
			r.err = err
			r.cur = nil
			return false
		}
		if !ok {
			r.cur = nil
			return false
		}
		r.cur = v
		r.i++
		return true
	}
	if r.i >= len(r.data) {
		r.i = len(r.data)
		return false
	}
	r.i++
	return true
}

// Values returns the current row. The slice aliases the result and must not be
// retained after the next call to Next.
// decodeRaw turns an encoded row into the values of the declared columns,
// computing a generated column that the record does not store.
func (r *Rows) decodeRaw(rr rawRow) ([]Value, error) {
	stored, err := DecodeRecordInto(r.buf, rr.rec)
	if err != nil {
		return nil, err
	}
	r.buf = stored[:0]
	vals, err := tableValuesFromStored(r.tab, rr.rowid, stored)
	if err != nil {
		return nil, err
	}
	if r.tab != nil && r.tab.RowidAlias >= 0 && r.tab.RowidAlias < len(vals) {
		vals[r.tab.RowidAlias] = Int(rr.rowid)
	}
	return vals, nil
}

// firstValueAt returns a non-null value of result column i, if any, without
// disturbing iteration. The driver uses it to report column types, which a scan
// kept in encoded form would otherwise not answer.
func (r *Rows) firstValueAt(i int) (Value, bool) {
	if r.raw != nil && !r.rawMaterialized {
		for _, rr := range r.raw {
			vals, err := r.decodeRaw(rr)
			if err != nil {
				return Null(), false
			}
			if r.direct {
				if i < len(vals) && vals[i].Kind != KindNull {
					return vals[i], true
				}
				continue
			}
			if i >= len(r.items) {
				return Null(), false
			}
			v, err := r.items[i].eval(rr.rowid, vals)
			if err != nil {
				return Null(), false
			}
			if v.Kind != KindNull {
				return v, true
			}
		}
		return Null(), false
	}
	for _, row := range r.data {
		if i < len(row) && row[i].Kind != KindNull {
			return row[i], true
		}
	}
	if len(r.data) > 0 && i < len(r.data[0]) {
		return r.data[0][i], true
	}
	return Null(), false
}

// nextRaw decodes and projects the next encoded row.
func (r *Rows) nextRaw() bool {
	if r.i >= len(r.raw) {
		r.cur = nil
		return false
	}
	rr := r.raw[r.i]
	r.i++
	if r.prog != nil && !r.direct {
		vals, count, err := DecodeRecordIndices(r.progBuf, rr.rec, r.prog.indices)
		if err == nil && count == len(r.tab.RecordSlots()) && len(vals) == len(r.prog.indices) {
			r.progBuf = vals[:0]
			if r.prog.exprs != nil {
				if cap(r.exprVals) < len(r.tab.Columns) {
					r.exprVals = make([]Value, len(r.tab.Columns))
				}
				exprVals := r.exprVals[:len(r.tab.Columns)]
				for i, col := range r.prog.indices {
					exprVals[col] = vals[i]
				}
				for _, col := range r.prog.aliases {
					exprVals[col] = Int(rr.rowid)
				}
				if cap(r.cur) < len(r.prog.exprs) {
					r.cur = make([]Value, 0, len(r.prog.exprs))
				}
				out := r.cur[:0]
				for _, e := range r.prog.exprs {
					v, err := e.eval(rr.rowid, exprVals)
					if err != nil {
						r.err = err
						return false
					}
					out = append(out, v)
				}
				r.cur = out
				return true
			}
			if cap(r.cur) < len(r.prog.ops) {
				r.cur = make([]Value, 0, len(r.prog.ops))
			}
			out := r.cur[:0]
			for i, pos := range r.prog.ops {
				if r.prog.rowid[i] {
					out = append(out, Int(rr.rowid))
				} else {
					out = append(out, vals[pos])
				}
			}
			r.cur = out
			return true
		}
	}
	vals, err := r.decodeRaw(rr)
	if err != nil {
		r.err = err
		return false
	}
	if r.direct && len(vals) == len(r.items) {
		r.cur = vals
		return true
	}
	if cap(r.cur) < len(r.items) {
		r.cur = make([]Value, 0, len(r.items))
	}
	out := r.cur[:0]
	for _, e := range r.items {
		v, err := e.eval(rr.rowid, vals)
		if err != nil {
			r.err = err
			return false
		}
		out = append(out, v)
	}
	r.cur = out
	return true
}

func (r *Rows) Values() []Value {
	if r.rawMaterialized {
		if r.i == 0 || r.i > len(r.data) {
			return nil
		}
		return r.data[r.i-1]
	}
	if r.raw != nil {
		if r.i == 0 {
			return nil
		}
		return r.cur
	}
	if r.stream != nil {
		if r.i == 0 {
			return nil
		}
		return r.cur
	}
	if r.i == 0 || r.i > len(r.data) {
		return nil
	}
	return r.data[r.i-1]
}

// Err returns the error that ended iteration, if any.
func (r *Rows) Err() error { return r.err }

// Close releases the result.
func (r *Rows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.data = nil
	r.cur = nil
	r.raw = nil
	r.rawMaterialized = false
	r.arena = nil
	if r.stream != nil {
		// A stream holds the database read lock, so closing is what releases it.
		r.stream.finish()
	}
	return nil
}

// Scan copies the current row into dest. It accepts *any, *string, *[]byte,
// *int, *int64, *int32, *float64, *float32, *bool and sql.Scanner.
func (r *Rows) Scan(dest ...any) error {
	v := r.Values()
	if v == nil {
		return fmt.Errorf("sqlite: Scan before Next")
	}
	if len(dest) != len(v) {
		return fmt.Errorf("sqlite: Scan got %d destinations for %d columns", len(dest), len(v))
	}
	for i := range dest {
		if dest[i] == nil {
			continue
		}
		if err := scanValue(dest[i], v[i]); err != nil {
			return fmt.Errorf("column %d: %w", i, err)
		}
	}
	return nil
}

func scanValue(dest any, v Value) error {
	if s, ok := dest.(sql.Scanner); ok {
		return s.Scan(driverValue(v))
	}
	switch d := dest.(type) {
	case *any:
		*d = driverValue(v)
	case *string:
		switch v.Kind {
		case KindNull:
			*d = ""
		case KindText:
			*d = string(v.Bytes)
		default:
			*d = fmt.Sprint(driverValue(v))
		}
	case *[]byte:
		switch v.Kind {
		case KindNull:
			*d = nil
		case KindBlob:
			*d = append([]byte(nil), v.Bytes...)
		case KindText:
			*d = []byte(v.Text(EncUTF8))
		default:
			*d = []byte(fmt.Sprint(driverValue(v)))
		}
	case *int:
		n, err := valueInt(v)
		if err != nil {
			return err
		}
		*d = int(n)
	case *int64:
		n, err := valueInt(v)
		if err != nil {
			return err
		}
		*d = n
	case *int32:
		n, err := valueInt(v)
		if err != nil {
			return err
		}
		*d = int32(n)
	case *float64:
		f, err := valueFloat(v)
		if err != nil {
			return err
		}
		*d = f
	case *float32:
		f, err := valueFloat(v)
		if err != nil {
			return err
		}
		*d = float32(f)
	case *bool:
		b, err := valueBool(v)
		if err != nil {
			return err
		}
		*d = b
	default:
		return fmt.Errorf("unsupported Scan destination %T", dest)
	}
	return nil
}

func driverValue(v Value) any {
	switch v.Kind {
	case KindNull:
		return nil
	case KindInt:
		return v.Int
	case KindFloat:
		return v.Float
	case KindText:
		return string(v.Bytes)
	case KindBlob:
		return append([]byte(nil), v.Bytes...)
	}
	return nil
}

func valueInt(v Value) (int64, error) {
	switch v.Kind {
	case KindInt:
		return v.Int, nil
	case KindFloat:
		return int64(v.Float), nil
	case KindText:
		n, err := strconv.ParseInt(strings.TrimSpace(string(v.Bytes)), 10, 64)
		if err != nil {
			f, e := strconv.ParseFloat(strings.TrimSpace(string(v.Bytes)), 64)
			if e != nil {
				return 0, err
			}
			return int64(f), nil
		}
		return n, nil
	case KindNull:
		return 0, nil
	}
	return 0, fmt.Errorf("cannot convert %s to integer", v.Kind)
}

func valueFloat(v Value) (float64, error) {
	switch v.Kind {
	case KindInt:
		return float64(v.Int), nil
	case KindFloat:
		return v.Float, nil
	case KindText:
		return strconv.ParseFloat(strings.TrimSpace(string(v.Bytes)), 64)
	case KindNull:
		return 0, nil
	}
	return 0, fmt.Errorf("cannot convert %s to real", v.Kind)
}

func valueBool(v Value) (bool, error) {
	switch v.Kind {
	case KindNull:
		return false, nil
	case KindInt:
		return v.Int != 0, nil
	case KindFloat:
		return v.Float != 0, nil
	}
	return false, fmt.Errorf("cannot convert %s to bool", v.Kind)
}

// Query runs a SELECT statement. It supports SELECT of columns, *, rowid
// and count(*), with a simple WHERE, ORDER BY and LIMIT.
func (db *DB) Query(query string, args ...any) (*Rows, error) {
	if db.sqlTx != nil {
		return db.sqlTx.Query(query, args...)
	}
	if db.tx != nil {
		return db.tx.Query(query, args...)
	}
	trimmed := skipSQLComments(query)
	if hasWordAt(trimmed, 0, "WITH") {
		if _, _, body, err := parseWith(trimmed); err == nil {
			b := strings.TrimSpace(body)
			if hasWordAt(b, 0, "INSERT") || hasWordAt(b, 0, "UPDATE") || hasWordAt(b, 0, "DELETE") {
				bound, err := bindArgs(trimmed, args)
				if err != nil {
					return nil, err
				}
				expanded, err := db.expandCTE(bound)
				if err != nil {
					return nil, err
				}
				return db.Query(expanded)
			}
		}
	}
	if hasWordAt(trimmed, 0, "EXPLAIN") {
		return db.ExplainSQL(trimmed)
	}
	if hasWordAt(trimmed, 0, "INSERT") || hasWordAt(trimmed, 0, "UPDATE") || hasWordAt(trimmed, 0, "DELETE") {
		if _, _, ok := splitReturning(trimmed); ok {
			return db.queryReturning(trimmed, args)
		}
		if db.pragmaIntValue("count_changes") != 0 {
			r, err := db.Exec(trimmed)
			if err != nil {
				return nil, err
			}
			return &Rows{cols: []string{"rows"}, data: [][]Value{{Int(r.RowsAffected)}}}, nil
		}
		if _, err := db.Exec(trimmed); err != nil {
			return nil, err
		}
		return &Rows{}, nil
	}
	if hasWordAt(trimmed, 0, "PRAGMA") {
		// A PRAGMA may need to write (a stored setting) or take its own read
		// transaction (integrity_check), so it runs before the read lock here.
		bound, err := bindArgs(trimmed, args)
		if err != nil {
			return nil, err
		}
		return db.pragmaRows(bound)
	}
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	// A snapshot keeps the state it adopted, so it does not refresh. Otherwise the
	// handle picks up the commits of other connections before reading, which costs
	// two stats and a header read per statement, so it is skipped when this is the
	// only writable handle: the read lock keeps other processes out and the path's
	// writer count keeps the connections of this process in view.
	//
	// When the refresh does run it replaces the header and the log, and a statement
	// reads both, so the refresh and the statement hold refreshMu together: two
	// readers on one handle share the read lock, and without this they race on that
	// state (the review's -race report).
	if db.tx == nil && db.snapStamp == nil {
		// A statement runs beside other statements (shared) and a refresh replaces
		// the header and the log (exclusive), so an unchanged stamp runs under the
		// shared lock and a changed one refreshes, then runs, under the exclusive
		// lock. Two readers of one handle therefore still run in parallel. The guard
		// reads db.refreshGen, which doRefresh writes, so it too is under the lock.
		db.refreshMu.RLock()
		if db.writable && db.pathLock.soleWriter(db.refreshGen) || db.stampUnchanged() {
			if err := lease1.revalidate(); err != nil {
				db.refreshMu.RUnlock()
				db.readUnlock(lease1)
				return nil, err
			}
			rows, err := db.query(query, args...)
			db.refreshMu.RUnlock()
			db.readUnlock(lease1)
			return rows, err
		}
		db.refreshMu.RUnlock()
		db.refreshMu.Lock()
		refreshErr := db.refreshForWrite()
		db.refreshMu.Unlock()
		if refreshErr != nil {
			db.readUnlock(lease1)
			return nil, refreshErr
		}
		// The statement must not run while this goroutine holds refreshMu exclusively: a
		// page that lives only in the write-ahead log is read under the lock shared, and an
		// RWMutex whose writer is the same goroutine deadlocks. Refresh, then return to the
		// shared path above.
		db.refreshMu.RLock()
		if err := lease1.revalidate(); err != nil {
			db.refreshMu.RUnlock()
			db.readUnlock(lease1)
			return nil, err
		}
		rows, err := db.query(query, args...)
		db.refreshMu.RUnlock()
		db.readUnlock(lease1)
		return rows, err
	}
	rows, err := db.query(query, args...)
	db.readUnlock(lease1)
	return rows, err
}

// refreshAndQuery picks up another connection's commits and then runs one statement,
// with refreshMu held exclusively.
func (db *DB) refreshAndQuery(query string, args []any) (*Rows, error) {
	if err := db.refreshForWrite(); err != nil {
		return nil, err
	}
	return db.query(query, args...)
}

func (db *DB) query(query string, args ...any) (*Rows, error) {
	query = skipSQLComments(query)
	bound := query
	paramSQL := false
	if hasWordAt(query, 0, "SELECT") {
		// An explicitly numbered placeholder (?5) binds like an ordinary one: the parsed
		// plan keeps its numbering and bindSelect binds by index, so the statement is not
		// rewritten and re-parsed for every execution. A compound SELECT does not bind this
		// way: its arms run as separate statements, so the arguments are substituted into
		// the text and each arm parses with them.
		// A named placeholder (:x, @x, $x) keeps the substitution path, which reads a name
		// that was not supplied as NULL, as the C library does when only some names are
		// bound.
		if _, _, compound := splitTopLevelCompound(query); !compound && !hasNamedParams(query) {
			if has, _ := sqlParams(query); has && !sqlHasSubquery(query) {
				paramSQL = true
			}
		}
	}
	if !paramSQL {
		var err error
		bound, err = bindArgs(query, args)
		if err != nil {
			return nil, err
		}
	}
	if hasWordAt(bound, 0, "PRAGMA") {
		return db.pragmaRows(bound)
	}
	if hasWordAt(bound, 0, "VALUES") {
		return queryValuesSQL(bound)
	}
	if hasWordAt(bound, 0, "WITH") {
		expanded, err := db.expandCTE(bound)
		if err != nil {
			return nil, err
		}
		return db.query(expanded)
	}
	if _, _, ok := splitTopLevelCompound(bound); ok {
		return db.queryCompound(bound)
	}
	var corr []corrSub
	expanded, err := expandSubqueries(bound, func(inner string) (*Rows, error) { return db.query(inner) }, true, &corr)
	if err != nil {
		return nil, err
	}
	bound = expanded
	q, err := db.cachedSelect(bound)
	if err != nil {
		return nil, err
	}
	if paramSQL {
		if err := bindSelect(q, args); err != nil {
			return nil, err
		}
	}
	applyQueryLikeCase(q, db.pragmaIntValue("case_sensitive_like") != 0)
	applyQueryDB(q, db)
	q.fullColumnNames = db.pragmaIntValue("full_column_names") != 0
	q.shortColumnNames = db.pragmaIntValue("short_column_names") != 0
	q.corr = corr
	if len(q.from) == 0 {
		return runNoFrom(q)
	}
	ts, err := db.loadFrom(q)
	if err != nil {
		return nil, err
	}
	if err := q.resolveJoin(ts); err != nil {
		return nil, err
	}
	ts, err = db.reorderCommaJoin(q, ts)
	if err != nil {
		return nil, err
	}
	if len(ts) > 1 || ts[0].tab == nil {
		if q.hasWindow() && !q.hasAggregate() && len(q.group) == 0 && q.having == nil && !windowOuterJoin(q.from) {
			return db.queryWindowJoin(q, ts)
		}
		return db.queryJoin(q, ts)
	}
	tab := ts[0].tab
	// Aggregate paths do not reach chooseIndex, so validate an INDEXED BY
	// hint here. Otherwise a count or grouped query would silently accept an
	// index that does not exist.
	if tab != nil && len(q.from) > 0 && q.from[0].indexedBy != "" {
		if _, err := db.chooseIndex(q, tab); err != nil {
			return nil, err
		}
	}
	if len(q.corr) > 0 {
		if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
			return db.queryGroup(q, tab, ts)
		}
		scan := func(t *Table, fn func(int64, []Value) error) error {
			return db.scanTable(t, func(rowid int64, vals []Value) error {
				vals = append([]Value(nil), vals...)
				if t.RowidAlias >= 0 && t.RowidAlias < len(vals) {
					vals[t.RowidAlias] = Int(rowid)
				}
				extra, err := db.evalCorr(q.corr, ts, vals)
				if err != nil {
					return err
				}
				vals = append(vals, extra...)
				return fn(rowid, vals)
			})
		}
		return runQuery(q, tab, scan)
	}
	if q.hasWindow() {
		if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
			return db.queryWindowGrouped(q, tab, ts)
		}
		return queryWindow(q, tab, db.scanTable)
	}
	if db.canRawScan(q, tab) {
		return db.queryRawScan(q, tab)
	}
	// count(*) needs no record: the row count is the number of cells in the
	// table's b-tree, which is read a page at a time.
	if q.count && plainCountStar(q) && len(q.corr) == 0 && len(q.order) == 0 &&
		!q.distinct && q.having == nil && !q.hasWindow() && tab.Module == "" && !tab.WithoutRowid && tab.RootPage != 0 &&
		(len(q.from) == 0 || q.from[0].indexedBy == "" && !q.from[0].notIndexed) {
		countRows := func(n int64) *Rows {
			var data [][]Value
			if q.offset == 0 && q.limit != 0 {
				data = [][]Value{{Int(n)}}
			}
			return &Rows{cols: []string{"count(*)"}, data: data}
		}
		if q.where == nil {
			n, err := db.countTableRows(tab)
			if err != nil {
				return nil, err
			}
			return countRows(n), nil
		}
		if compileRawProgram(tab, []qexpr{q.where}) != nil {
			n, err := db.rawCountWhere(q, tab)
			if err == nil {
				return countRows(n), nil
			}
			if err != errRawProgramFallback {
				return nil, err
			}
		}
	}
	// A select list holding only min(col) or max(col) reads one index edge.
	if v, names, ok, err := db.minMaxIndexValue(q, tab); err != nil {
		return nil, err
	} else if ok {
		return &Rows{cols: names, data: [][]Value{{v}}}, nil
	}
	if plan := db.chooseGroupIndex(q, tab); plan != nil {
		// Every column the grouping or distinct phase reads lives in the
		// index, so the scan never visits the table.
		scan := indexPlanScanFunc(db, q, plan)
		if q.hasAggregate() || len(q.group) > 0 {
			return db.queryGroupScan(q, tab, ts, scan)
		}
		return runQuery(q, tab, scan)
	}
	if q.hasAggregate() || len(q.group) > 0 {
		return db.queryGroup(q, tab, ts)
	}
	if rows, used, err := db.queryWithIndex(q, tab); used || err != nil {
		return rows, err
	}
	if key := pkPrefixValues(tab, q.where); len(key) > 0 {
		// The WHERE pins a leading run of a WITHOUT ROWID table's primary key, so the scan
		// seeks to it instead of walking the table.
		if served, _, reverse := pkOrderDirectionFrom(tab, q.order, len(key)); served && !reverse {
			q2 := *q
			q2.order = nil
			return runQuery(&q2, tab, func(_ *Table, fn func(int64, []Value) error) error {
				return db.scanWithoutRowidPrefix(tab, key, func(_ int64, vals []Value, _ int) error {
					return fn(0, vals)
				})
			})
		}
		return runQuery(q, tab, func(_ *Table, fn func(int64, []Value) error) error {
			return db.scanWithoutRowidPrefix(tab, key, func(_ int64, vals []Value, _ int) error {
				return fn(0, vals)
			})
		})
	}
	if served, prefix, reverse := pkOrderDirection(tab, q.order); prefix > 0 {
		// A WITHOUT ROWID table's rows are stored in primary key order, so a scan yields the
		// leading run of ORDER BY <key columns> and needs no sorter for it; an all-descending
		// run reads the key backwards. When the run is only a prefix, the sorter still runs
		// and keeps the scan's order among equal prefixes.
		scan := db.scanTable
		scanReuse := db.scanTableReuse
		if reverse {
			rev := func(_ *Table, fn func(int64, []Value) error) error {
				return db.scanWithoutRowidReverse(tab, func(_ int64, vals []Value, _ int) error {
					return fn(0, vals)
				})
			}
			scan, scanReuse = rev, rev
		}
		if served {
			q2 := *q
			q2.order = nil
			return runQuery(&q2, tab, scan, scanReuse)
		}
		return runQuery(q, tab, scan, scanReuse)
	}
	r, hasRange := rowidBounds(tab, q.where)
	if desc, ok := rowidOrderTerm(q, tab); ok {
		// A table scan already visits rows in rowid order, so ordering by it
		// needs no sorter; a bounded range runs forward or backward.
		q2 := *q
		q2.order = nil
		if hasRange {
			if desc {
				return runQuery(&q2, tab, func(_ *Table, fn func(int64, []Value) error) error {
					return db.scanRowidRangeReverse(tab, r, fn)
				})
			}
			return runQuery(&q2, tab, func(_ *Table, fn func(int64, []Value) error) error {
				return db.scanRowidRange(tab, r, fn)
			})
		}
		if desc {
			return runQuery(&q2, tab, db.scanTableReverse, db.scanTableReuseReverse)
		}
		return runQuery(&q2, tab, db.scanTable, db.scanTableReuse)
	}
	if hasRange {
		return runQuery(q, tab, func(_ *Table, fn func(int64, []Value) error) error {
			return db.scanRowidRange(tab, r, fn)
		})
	}
	return runQuery(q, tab, db.scanTable, db.scanTableReuse)
}

// Query runs the same SELECT subset against the uncommitted state of a write
// transaction.
func (t *Tx) Query(query string, args ...any) (*Rows, error) {
	query = skipSQLComments(query)
	paramSQL := false
	bound := query
	if !(hasWordAt(query, 0, "INSERT") || hasWordAt(query, 0, "UPDATE") || hasWordAt(query, 0, "DELETE") ||
		hasWordAt(query, 0, "VALUES") || hasWordAt(query, 0, "PRAGMA") || hasWordAt(query, 0, "WITH")) {
		if _, _, ok := splitTopLevelCompound(query); !ok {
			if has, _ := sqlParams(query); has && !sqlHasSubquery(query) && !hasExplicitParamNumbers(query) {
				paramSQL = true
			}
		}
	}
	if has, _ := sqlParams(query); has && !paramSQL {
		// A RETURNING statement binds its parameters in the executor instead of
		// splicing them into the text.
		if _, _, ok := splitReturning(query); ok {
			paramSQL = true
		}
	}
	var err error
	if !paramSQL {
		bound, err = bindArgs(query, args)
		if err != nil {
			return nil, err
		}
	}
	if hasWordAt(bound, 0, "INSERT") || hasWordAt(bound, 0, "UPDATE") || hasWordAt(bound, 0, "DELETE") {
		if dml, ret, ok := splitReturning(bound); ok {
			t.returningText = ret
			var err error
			if paramSQL {
				// The query text still carries its placeholders.
				_, err = t.ExecArgs(dml, args...)
			} else {
				_, err = t.Exec(dml)
			}
			if err != nil {
				return nil, err
			}
			return &Rows{cols: t.retCols, data: t.retRows}, nil
		}
		if t.db.pragmaIntValue("count_changes") != 0 {
			r, err := t.Exec(bound)
			if err != nil {
				return nil, err
			}
			return &Rows{cols: []string{"rows"}, data: [][]Value{{Int(r.RowsAffected)}}}, nil
		}
		if _, err := t.Exec(bound); err != nil {
			return nil, err
		}
		return &Rows{}, nil
	}
	if hasWordAt(bound, 0, "VALUES") {
		return queryValuesSQL(bound)
	}
	if hasWordAt(bound, 0, "PRAGMA") {
		return t.db.pragmaRows(bound)
	}
	if hasWordAt(bound, 0, "WITH") {
		expanded, err := t.expandCTE(bound)
		if err != nil {
			return nil, err
		}
		return t.Query(expanded)
	}
	if _, _, ok := splitTopLevelCompound(bound); ok {
		return queryCompoundRows(func(q string) (*Rows, error) { return t.Query(q) }, bound)
	}
	bound, err = expandSubqueries(bound, func(inner string) (*Rows, error) { return t.Query(inner) }, false, nil)
	if err != nil {
		return nil, err
	}
	q, err := t.db.cachedSelect(bound)
	if err != nil {
		return nil, err
	}
	if paramSQL {
		if err := bindSelect(q, args); err != nil {
			return nil, err
		}
	}
	applyQueryLikeCase(q, t.db.pragmaIntValue("case_sensitive_like") != 0)
	applyQueryDB(q, t.db)
	q.fullColumnNames = t.db.pragmaIntValue("full_column_names") != 0
	q.shortColumnNames = t.db.pragmaIntValue("short_column_names") != 0
	if len(q.from) == 0 {
		return runNoFrom(q)
	}
	complex := len(q.from) > 1
	for _, f := range q.from {
		if f.subquery != "" || f.funcName != "" || f.table == "" || f.schema != "" {
			complex = true
		}
		if f.table != "" {
			if vt := t.tables[foldName(f.table)]; vt != nil && vt.Virtual {
				complex = true
			}
			if _, ok := t.db.tempHasTable(f.table); ok {
				complex = true
			}
		}
	}
	if complex {
		ts, err := t.loadFromRows(q)
		if err != nil {
			return nil, err
		}
		if err := q.resolveJoin(ts); err != nil {
			return nil, err
		}
		ts, err = t.db.reorderCommaJoin(q, ts)
		if err != nil {
			return nil, err
		}
		if q.hasWindow() && !q.hasAggregate() && len(q.group) == 0 && q.having == nil && !windowOuterJoin(q.from) {
			return t.db.queryWindowJoin(q, ts)
		}
		return t.db.queryJoin(q, ts)
	}
	tab, ok := t.tables[foldName(q.table)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, q.table)
	}
	if err := q.resolve(tab); err != nil {
		return nil, err
	}
	if q.hasWindow() {
		if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
			return t.db.queryWindowGroupedScan(q, tab, []joinTable{{tab: tab, offset: 0}}, t.w.scanTable)
		}
		return queryWindow(q, tab, t.w.scanTable)
	}
	if q.hasAggregate() || len(q.group) > 0 || q.having != nil {
		return t.db.queryGroupScan(q, tab, []joinTable{{tab: tab, offset: 0}}, t.w.scanTable)
	}
	if r, ok := rowidBounds(tab, q.where); ok {
		return runQuery(q, tab, func(tab *Table, fn func(int64, []Value) error) error {
			return t.w.scanTableRange(tab, r, fn)
		})
	}
	return runQuery(q, tab, t.w.scanTable, t.w.scanTableReuse)
}

func (t *Tx) loadFromRows(q *selectQuery) ([]joinTable, error) {
	ts := make([]joinTable, 0, len(q.from))
	offset := 0
	for _, f := range q.from {
		if f.schema != "" && !strings.EqualFold(f.schema, "main") && !strings.EqualFold(f.schema, "temp") {
			ad := t.db.attached[foldName(f.schema)]
			if ad == nil {
				return nil, fmt.Errorf("%w: no such database: %s", ErrNoTable, f.schema)
			}
			if t.db.attachedTx(ad) != nil {
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				rel, err := t.db.attachedRelationRows(ad, f.table, alias, offset)
				if err != nil {
					return nil, err
				}
				ts = append(ts, rel)
				offset += len(rel.names)
				continue
			}
			tab, err := ad.tableLookup(f.table)
			if err != nil {
				v := ad.viewLookup(f.table)
				if v == nil {
					return nil, err
				}
				r, err := ad.Query(v.Text)
				if err != nil {
					return nil, err
				}
				names := append([]string(nil), r.Columns()...)
				var rows [][]Value
				for r.Next() {
					rows = append(rows, append([]Value(nil), r.Values()...))
				}
				err = r.Err()
				r.Close()
				if err != nil {
					return nil, err
				}
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
				offset += len(names)
				continue
			}
			names := make([]string, len(tab.Columns))
			for i, c := range tab.Columns {
				names[i] = c.Name
			}
			var rows [][]Value
			lease2, err := ad.readLock()
			if err != nil {
				return nil, err
			}
			err = ad.scanTable(tab, func(rowid int64, vals []Value) error {
				vals = append([]Value(nil), vals...)
				if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
					vals[tab.RowidAlias] = Int(rowid)
				}
				rows = append(rows, vals)
				return nil
			})
			ad.readUnlock(lease2)
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			jt := joinTable{rows: rows, names: names, alias: alias, offset: offset, fts: isBasicFTSModule(tab.Module), ftsTok: ftsTokenizerFor(tab),
				ftsTokens: t.db.ftsTokensGet(tab.Name)}
			if jt.fts && ftsRelationHidesText(tab) {
				jt.ftsHides = true
				jt.ftsContentless = ftsOptionsFor(tab).contentless()
				if virtualRowidModule(tab.Module) {
					jt.rowidExtra = len(names) * 2
				}
			} else if virtualRowidModule(tab.Module) {
				jt.rowidExtra = len(names)
			}
			ts = append(ts, jt)
			offset += len(names)
			continue
		}
		if f.subquery != "" {
			r, err := t.Query(f.subquery)
			if err != nil {
				return nil, err
			}
			names := append([]string(nil), r.Columns()...)
			var rows [][]Value
			for r.Next() {
				rows = append(rows, append([]Value(nil), r.Values()...))
			}
			err = r.Err()
			r.Close()
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
			offset += len(names)
			continue
		}
		if f.funcName == "" && strings.HasPrefix(f.table, "pragma_") {
			f.funcName = f.table
			f.table = ""
		}
		if f.funcName != "" {
			var names []string
			var rows [][]Value
			var err error
			if strings.HasPrefix(f.funcName, "pragma_") {
				names, rows, err = pragmaTableFunction(t.db, f.funcName, f.funcArgs)
			} else if f.funcName == "generate_series" {
				names, rows, err = generateSeriesRelation(f.funcArgs)
			} else if f.funcName == "json_each" || f.funcName == "json_tree" {
				names, rows, err = jsonEachRelation(f.funcName, f.funcArgs)
			} else if f.funcName == "fsdir" {
				names, rows, err = fsdirRelation(f.funcArgs)
			} else if f.funcName == "tables_used" {
				names, rows, err = t.db.tablesUsedRelation(f.funcArgs)
			} else {
				return nil, fmt.Errorf("%w: table function %s", ErrNoTable, f.funcName)
			}
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.funcName
			}
			rid := 0
			if strings.HasPrefix(f.funcName, "pragma_") || f.funcName == "json_each" || f.funcName == "json_tree" || f.funcName == "generate_series" || f.funcName == "fsdir" || f.funcName == "tables_used" {
				rid = len(names)
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rid})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "main")) && isMainSchemaName(f.table) {
			entries, err := t.db.entries()
			if err != nil {
				return nil, err
			}
			names, rows := masterRelation(entries)
			rowidExtra := len(names)
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rowidExtra})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "temp")) && (isTempSchemaName(f.table) || (strings.EqualFold(f.schema, "temp") && isMainSchemaName(f.table))) {
			var entries []Entry
			if t.db.temp != nil {
				var err error
				entries, err = t.db.temp.entries()
				if err != nil {
					return nil, err
				}
			}
			names, rows := masterRelation(entries)
			rowidExtra := len(names)
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset, rowidExtra: rowidExtra})
			offset += len(names)
			continue
		}
		if (f.schema == "" || strings.EqualFold(f.schema, "temp")) && t.db.temp != nil {
			if tt, ok := t.db.tempHasTable(f.table); ok {
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				rel, err := tempRelation(t.db.temp, tt, alias, offset)
				if err != nil {
					return nil, err
				}
				ts = append(ts, rel)
				offset += len(rel.names)
				continue
			}
			if v := t.db.temp.viewLookup(f.table); v != nil {
				r, err := t.db.temp.Query(v.Text)
				if err != nil {
					return nil, err
				}
				names := append([]string(nil), r.Columns()...)
				var rows [][]Value
				for r.Next() {
					rows = append(rows, append([]Value(nil), r.Values()...))
				}
				err = r.Err()
				r.Close()
				if err != nil {
					return nil, err
				}
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
				offset += len(names)
				continue
			}
		}
		tab := t.tables[foldName(f.table)]
		if tab == nil {
			if v := t.views[foldName(f.table)]; v != nil {
				r, err := t.Query(v.Text)
				if err != nil {
					return nil, err
				}
				names := append([]string(nil), r.Columns()...)
				var rows [][]Value
				for r.Next() {
					rows = append(rows, append([]Value(nil), r.Values()...))
				}
				err = r.Err()
				r.Close()
				if err != nil {
					return nil, err
				}
				alias := f.alias
				if alias == "" {
					alias = f.table
				}
				ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
				offset += len(names)
				continue
			}
			return nil, fmt.Errorf("%w: %s", ErrNoTable, f.table)
		}
		if tab.Virtual {
			names, rows, err := virtualTableRelation(t.db, tab, q)
			if err != nil {
				return nil, err
			}
			alias := f.alias
			if alias == "" {
				alias = f.table
			}
			jt := joinTable{rows: rows, names: names, alias: alias, offset: offset, fts: isBasicFTSModule(tab.Module), ftsTok: ftsTokenizerFor(tab),
				ftsTokens: t.db.ftsTokensGet(tab.Name)}
			if jt.fts && ftsRelationHidesText(tab) {
				jt.ftsHides = true
				jt.ftsContentless = ftsOptionsFor(tab).contentless()
				if virtualRowidModule(tab.Module) {
					jt.rowidExtra = len(names) * 2
				}
			} else if virtualRowidModule(tab.Module) {
				jt.rowidExtra = len(names)
			}
			ts = append(ts, jt)
			offset += len(names)
			continue
		}
		names := make([]string, len(tab.Columns))
		for i, c := range tab.Columns {
			names[i] = c.Name
		}
		var rows [][]Value
		if err := t.scanRows(tab, func(rowid int64, vals []Value) error {
			vals = append([]Value(nil), vals...)
			if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
				vals[tab.RowidAlias] = Int(rowid)
			}
			rows = append(rows, vals)
			return nil
		}); err != nil {
			return nil, err
		}
		alias := f.alias
		if alias == "" {
			alias = f.table
		}
		ts = append(ts, joinTable{rows: rows, names: names, alias: alias, offset: offset})
		offset += len(names)
	}
	return ts, nil
}

type scanFunc func(*Table, func(rowid int64, vals []Value) error) error

func runNoFrom(q *selectQuery) (*Rows, error) {
	if len(q.group) > 0 || q.having != nil || q.hasAggregate() {
		return nil, fmt.Errorf("%w: aggregate without FROM", ErrUnsupported)
	}
	vals := make([]Value, len(q.items))
	cols := make([]string, len(q.items))
	for i, it := range q.items {
		cols[i] = it.label
		if cols[i] == "" {
			cols[i] = it.name
		}
		v, err := it.expr.eval(0, nil)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	if q.where != nil {
		ok, err := q.where.eval(0, nil)
		if err != nil {
			return nil, err
		}
		if !truth(ok) {
			return &Rows{cols: cols}, nil
		}
	}
	data := [][]Value{vals}
	if q.distinct {
		data = [][]Value{vals}
	}
	if len(q.order) > 0 {
		// One row has no order to change.
	}
	if q.offset > 0 {
		data = nil
	}
	if q.limit == 0 {
		data = nil
	}
	return &Rows{cols: cols, data: data}, nil
}

func selectColumnName(q *selectQuery, it selectItem) string {
	if it.label != "" {
		return it.label
	}
	if c, ok := it.expr.(*qcol); ok {
		if q.fullColumnNames && c.table != "" {
			return c.table + "." + c.name
		}
		if !q.shortColumnNames && c.qualified && c.table != "" {
			return c.table + "." + c.name
		}
	}
	return it.name
}

// plainCountStar reports whether the select list is exactly count(*) with no
// FILTER and no DISTINCT, which is the shape that needs no record at all.
func plainCountStar(q *selectQuery) bool {
	if len(q.items) != 1 {
		return false
	}
	a, ok := q.items[0].expr.(*aggExpr)
	return ok && a.name == "count" && a.star && a.filter == nil && !a.distinct
}

// rawRow is one scanned row kept in its encoded form.
type rawRow struct {
	rowid int64
	rec   []byte
}

// rawRowIter walks a table's encoded records, optionally restricted to the
// rowid range proved by the WHERE clause. The predicate is still evaluated by
// the caller, so the range only has to be a superset of the matching rows.
type rawRowIter struct {
	cur     *TableCursor
	r       rowidRangeSpec
	ranged  bool
	atFirst bool
	done    bool
}

func (db *DB) newRawRowIter(tab *Table, where qexpr) (*rawRowIter, error) {
	r, ok := rowidBounds(tab, where)
	return db.newRawRowIterRange(tab, r, ok)
}

func (db *DB) newRawRowIterRange(tab *Table, r rowidRangeSpec, ranged bool) (*rawRowIter, error) {
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return nil, err
	}
	it := &rawRowIter{cur: cur}
	if !ranged {
		return it, nil
	}
	it.r = r
	it.ranged = true
	if r.empty() {
		it.done = true
		return it, nil
	}
	if r.hasLo {
		if err := cur.SeekRowid(r.lo); err != nil {
			return nil, err
		}
		it.atFirst = true
	}
	return it, nil
}

func (it *rawRowIter) Next() (int64, []byte, error) {
	if it.done {
		return 0, nil, io.EOF
	}
	for {
		rowid, payload, err := it.cur.Next()
		if err != nil {
			return 0, nil, err
		}
		if it.ranged {
			if it.atFirst && rowid == it.r.lo && !it.r.loInc {
				continue
			}
			it.atFirst = false
			if it.r.hasHi && (rowid > it.r.hi || rowid == it.r.hi && !it.r.hiInc) {
				it.done = true
				return 0, nil, io.EOF
			}
		}
		return rowid, payload, nil
	}
}

type rawKeyedRow struct {
	raw  rawRow
	keys []Value
	seq  int
}

type rawOrderHeap struct {
	rows []rawKeyedRow
	cmps []orderComp
}

func (h *rawOrderHeap) Len() int { return len(h.rows) }
func (h *rawOrderHeap) less(i, j int) bool {
	a, b := h.rows[i].keys, h.rows[j].keys
	for k := range h.cmps {
		c := h.cmps[k].compare(a[k], b[k])
		if c == 0 {
			continue
		}
		return c < 0
	}
	return h.rows[i].seq < h.rows[j].seq
}

// Less is inverted so the root is the worst row still retained: the one a
// better candidate replaces.
func (h *rawOrderHeap) Less(i, j int) bool { return h.less(j, i) }
func (h *rawOrderHeap) Swap(i, j int)      { h.rows[i], h.rows[j] = h.rows[j], h.rows[i] }
func (h *rawOrderHeap) Push(x any)         { h.rows = append(h.rows, x.(rawKeyedRow)) }
func (h *rawOrderHeap) Pop() any {
	old := h.rows
	n := len(old)
	x := old[n-1]
	h.rows = old[:n-1]
	return x
}

// rawKeysStayValid reports whether the key values own their storage. Numeric
// and NULL values do; text and blob values may point into the scanned page.
func rawKeysStayValid(keys []Value) bool {
	for _, v := range keys {
		if v.Kind == KindText || v.Kind == KindBlob {
			return false
		}
	}
	return true
}

// byteArena hands out byte slices that stay valid for the life of a result set,
// so keeping the encoded records of a scan costs one allocation per chunk instead
// of one per row.
type byteArena struct {
	chunks [][]byte
	cur    []byte
}

func (a *byteArena) copyOf(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return nil
	}
	if len(a.cur) < n {
		// Start with a small chunk so a point query does not allocate 64 KiB for one
		// value. Later chunks stay large so a full scan does not pay an allocation
		// per row.
		size := 256
		if len(a.chunks) > 0 {
			size = 64 << 10
		}
		if n > size {
			size = n
		}
		a.cur = make([]byte, size)
		a.chunks = append(a.chunks, a.cur)
	}
	out := a.cur[:n:n]
	copy(out, b)
	a.cur = a.cur[n:]
	return out
}

// canRawScan reports whether the query can answer with encoded rows: a plain
// single-table scan, with an optional compiled filter and a bounded ORDER BY.
func (db *DB) canRawScan(q *selectQuery, tab *Table) bool {
	if tab == nil || tab.RootPage == 0 || tab.WithoutRowid || tab.Module != "" {
		return false
	}
	if len(q.from) > 0 && (q.from[0].indexedBy != "" || q.from[0].notIndexed) {
		return false
	}
	// An index scan can return rows in index order, which differs from table
	// order for a range predicate. Use the raw scan only when the planner would
	// not choose an index for this statement.
	indexes, err := db.Indexes()
	if err != nil {
		return false
	}
	hasIndex := false
	for _, ix := range indexes {
		if foldName(ix.TblName) == foldName(tab.Name) {
			hasIndex = true
			break
		}
	}
	if hasIndex {
		plan, err := db.chooseIndex(q, tab)
		if err != nil || plan != nil {
			return false
		}
	}
	if q.where != nil {
		if compileRawProgram(tab, []qexpr{q.where}) == nil {
			return false
		}
	}
	if len(q.order) > 0 {
		// A table scan already yields rowid order, and the planner can stop it
		// as soon as the LIMIT is satisfied. Keep that path; a raw top-N heap
		// would walk the whole table first.
		if _, ok := rowidOrderTerm(q, tab); ok {
			return false
		}
		if q.limit <= 0 || q.limit > 4096 || q.offset > 4096-q.limit {
			return false
		}
		exprs := make([]qexpr, len(q.order))
		for i, o := range q.order {
			exprs[i] = o.expr
		}
		if compileRawProgram(tab, exprs) == nil {
			return false
		}
	}
	if len(q.corr) > 0 || len(q.group) > 0 ||
		q.having != nil || q.distinct || q.count || q.reverse || q.hasWindow() || q.hasAggregate() {
		return false
	}
	return len(q.items) > 0
}

// rawCountWhere counts the rows that satisfy q.where without materialising them.
func (db *DB) rawCountWhere(q *selectQuery, tab *Table) (int64, error) {
	filter := compileRawProgram(tab, []qexpr{q.where})
	if filter == nil {
		return 0, errRawProgramFallback
	}
	if r, hasRange := rowidBounds(tab, q.where); hasRange {
		return db.rawCountRowidRange(tab, r, filter)
	}
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return 0, err
	}
	var n int64
	var vals, exprVals []Value
	for {
		rowid, payload, err := cur.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		v, vb, eb, err := evalRawProgram(filter, tab, rowid, payload, vals, exprVals)
		vals, exprVals = vb, eb
		if err != nil {
			return 0, err
		}
		if truth(v) {
			n++
		}
	}
	return n, nil
}

// rawCountRowidRange counts a compiled filter over just the rowids in r. The
// table walk is the same one scanRowidRange uses, but the records stay encoded.
func (db *DB) rawCountRowidRange(tab *Table, r rowidRangeSpec, filter *rawProgram) (int64, error) {
	it, err := db.newRawRowIterRange(tab, r, true)
	if err != nil {
		return 0, err
	}
	var n int64
	var vals, exprVals []Value
	for {
		rowid, payload, err := it.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		v, vb, eb, err := evalRawProgram(filter, tab, rowid, payload, vals, exprVals)
		vals, exprVals = vb, eb
		if err != nil {
			return 0, err
		}
		if truth(v) {
			n++
		}
	}
}

// queryRawScan reads the table and keeps each record encoded, so the caller
// decodes only the rows it iterates over.
func (db *DB) queryRawScan(q *selectQuery, tab *Table) (*Rows, error) {
	it, err := db.newRawRowIter(tab, q.where)
	if err != nil {
		return nil, err
	}
	var filter *rawProgram
	if q.where != nil {
		filter = compileRawProgram(tab, []qexpr{q.where})
		if filter == nil {
			return runQuery(q, tab, db.scanTable)
		}
	}
	var arena byteArena
	rows := make([]rawRow, 0, 64)
	var orderProg *rawProgram
	if len(q.order) > 0 {
		exprs := make([]qexpr, len(q.order))
		for i, o := range q.order {
			exprs[i] = o.expr
		}
		orderProg = compileRawProgram(tab, exprs)
		if orderProg == nil {
			return runQuery(q, tab, db.scanTable)
		}
	}
	if orderProg != nil {
		colls := make([]string, len(q.order))
		for k, o := range q.order {
			colls[k] = exprCollation(o.expr)
		}
		cmps := newOrderComps(q.order, colls)
		if q.limit <= 0 || q.limit > 4096 || q.offset > 4096-q.limit {
			return runQuery(q, tab, db.scanTable)
		}
		keep := q.limit + q.offset
		h := &rawOrderHeap{cmps: cmps}
		heap.Init(h)
		var filterVals, filterExprs, orderVals, orderExprs, keyScratch, keepVals, keepExprs, keepScratch []Value
		seq := 0
		for {
			rowid, payload, err := it.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if filter != nil {
				v, vb, eb, err := evalRawProgram(filter, tab, rowid, payload, filterVals, filterExprs)
				filterVals, filterExprs = vb, eb
				if err == errRawProgramFallback {
					return runQuery(q, tab, db.scanTable)
				}
				if err != nil {
					return nil, err
				}
				if !truth(v) {
					continue
				}
			}
			rowSeq := seq
			seq++
			keys, vb, eb, ob, err := evalRawProgramAll(orderProg, tab, rowid, payload, orderVals, orderExprs, keyScratch)
			orderVals, orderExprs, keyScratch = vb, eb, ob
			if err == errRawProgramFallback {
				return runQuery(q, tab, db.scanTable)
			}
			if err != nil {
				return nil, err
			}
			if h.Len() < keep {
				rec := arena.copyOf(payload)
				keyCopy := keys
				if !rawKeysStayValid(keys) {
					stable, vb2, eb2, ob2, err := evalRawProgramAll(orderProg, tab, rowid, rec, keepVals, keepExprs, keepScratch)
					keepVals, keepExprs, keepScratch = vb2, eb2, ob2
					if err == errRawProgramFallback {
						return runQuery(q, tab, db.scanTable)
					}
					if err != nil {
						return nil, err
					}
					keyCopy = stable
				}
				heap.Push(h, rawKeyedRow{raw: rawRow{rowid: rowid, rec: rec}, keys: append([]Value(nil), keyCopy...), seq: rowSeq})
				continue
			}
			less := false
			for k := range cmps {
				c := cmps[k].compare(keys[k], h.rows[0].keys[k])
				if c == 0 {
					continue
				}
				less = c < 0
				break
			}
			if !less {
				continue
			}
			rec := arena.copyOf(payload)
			keyCopy := keys
			if !rawKeysStayValid(keys) {
				stable, vb2, eb2, ob2, err := evalRawProgramAll(orderProg, tab, rowid, rec, keepVals, keepExprs, keepScratch)
				keepVals, keepExprs, keepScratch = vb2, eb2, ob2
				if err == errRawProgramFallback {
					return runQuery(q, tab, db.scanTable)
				}
				if err != nil {
					return nil, err
				}
				keyCopy = stable
			}
			keys = append(h.rows[0].keys[:0], keyCopy...)
			h.rows[0] = rawKeyedRow{raw: rawRow{rowid: rowid, rec: rec}, keys: keys, seq: rowSeq}
			heap.Fix(h, 0)
		}
		sort.SliceStable(h.rows, func(i, j int) bool { return h.less(i, j) })
		start := q.offset
		if start > len(h.rows) {
			start = len(h.rows)
		}
		rows = make([]rawRow, 0, len(h.rows)-start)
		for _, kr := range h.rows[start:] {
			rows = append(rows, kr.raw)
		}
	} else {
		skipped := 0
		var filterVals, filterExprs []Value
		items := make([]qexpr, len(q.items))
		for i, it := range q.items {
			items[i] = it.expr
		}
		proj := compileRawProgram(tab, items)
		materialize := proj != nil && len(items) == 1
		var data [][]Value
		var dataVals []Value
		dataChunk := 64
		var projVals, projExprs, projOut []Value
		emitted := 0
		for {
			rowid, payload, err := it.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if filter != nil {
				v, vb, eb, err := evalRawProgram(filter, tab, rowid, payload, filterVals, filterExprs)
				filterVals, filterExprs = vb, eb
				if err == errRawProgramFallback {
					return runQuery(q, tab, db.scanTable)
				}
				if err != nil {
					return nil, err
				}
				if !truth(v) {
					continue
				}
			}
			if skipped < q.offset {
				skipped++
				continue
			}
			if q.limit >= 0 && emitted >= q.limit {
				break
			}
			if !materialize {
				rows = append(rows, rawRow{rowid: rowid, rec: arena.copyOf(payload)})
				emitted++
				continue
			}
			projected, vb, eb, out, err := evalRawProgramAll(proj, tab, rowid, payload, projVals, projExprs, projOut)
			projVals, projExprs, projOut = vb, eb, out
			if err == errRawProgramFallback {
				return runQuery(q, tab, db.scanTable)
			}
			if err != nil {
				return nil, err
			}
			if len(dataVals) < len(projected) {
				// The first chunk stays small so a point query does not allocate a
				// 4096-value block (about 192 KB) for one row. Later chunks use the large
				// size so a full scan keeps its low allocation count.
				size := dataChunk
				if size < 4096 {
					dataChunk = 4096
				}
				if len(projected) > size {
					size = len(projected)
				}
				dataVals = make([]Value, size)
			}
			rowVals := dataVals[:len(projected)]
			dataVals = dataVals[len(projected):]
			for i, v := range projected {
				if (v.Kind == KindText || v.Kind == KindBlob) && len(v.Bytes) > 0 {
					v.Bytes = arena.copyOf(v.Bytes)
				}
				rowVals[i] = v
			}
			data = append(data, rowVals)
			emitted++
		}
		if materialize {
			cols := make([]string, len(q.items))
			for i, it := range q.items {
				cols[i] = selectColumnName(q, it)
			}
			return &Rows{cols: cols, data: data, raw: []rawRow{{}}, rawMaterialized: true, arena: &arena, items: items, tab: tab, prog: proj}, nil
		}
	}
	cols := make([]string, len(q.items))
	items := make([]qexpr, len(q.items))
	direct := len(q.items) == len(tab.Columns)
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
		items[i] = it.expr
		if c, ok := it.expr.(*qcol); !ok || c.idx != i || c.table != "" && !strings.EqualFold(c.table, tab.Name) {
			direct = false
		}
	}
	if len(rows) == 0 {
		direct = false
	}
	out := &Rows{cols: cols, raw: rows, arena: &arena, items: items, tab: tab, direct: direct, prog: compileRawProgram(tab, items)}
	if !direct && len(rows) > 0 {
		// Project the first row once so a bad expression (an arity error, a row
		// value in the select list) still surfaces from Query, as it does on the
		// materialising path, instead of from the first Next.
		rr := rows[0]
		vals, err := out.decodeRaw(rr)
		if err != nil {
			return nil, err
		}
		for _, e := range items {
			if _, err := e.eval(rr.rowid, vals); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// countTableRows counts a table's rows by walking its b-tree pages, without
// decoding a single record. The caller must hold the database read lock; the
// pages are read through the immutable page view, not copied. A WITHOUT ROWID table keeps rows in the interior
// pages of its primary key index too, so there every page contributes.
func (db *DB) countTableRows(t *Table) (int64, error) {
	if t.RootPage == 0 {
		return 0, nil
	}
	var n int64
	stack := []uint32{t.RootPage}
	visited := 0
	for len(stack) > 0 {
		pgno := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited++; visited > 1<<20 {
			return 0, fmt.Errorf("%w: table %s b-tree does not terminate", ErrCorrupt, t.Name)
		}
		// The caller holds the read lock, so the page view is used directly
		// instead of Page, which locks and copies per page.
		p, err := db.pageView(pgno)
		if err != nil {
			return 0, err
		}
		ph, err := parsePageHeader(p, pgno)
		if err != nil {
			return 0, err
		}
		if p[ph.hdrOff] == byte(pageLeafTable) || p[ph.hdrOff] == byte(pageLeafIndex) || t.WithoutRowid {
			n += int64(ph.nCells)
		}
		if ph.typ.isInterior() {
			for i := 0; i < ph.nCells; i++ {
				off, err := cellOffset(p, ph, i)
				if err != nil {
					return 0, err
				}
				if off+4 > len(p) {
					return 0, fmt.Errorf("%w: table %s interior cell is truncated", ErrCorrupt, t.Name)
				}
				stack = append(stack, binary.BigEndian.Uint32(p[off:]))
			}
			if ph.rightChild != 0 {
				stack = append(stack, ph.rightChild)
			}
		}
	}
	return n, nil
}

// errScanDone stops a scan early when a plain LIMIT has been satisfied.
var errScanDone = errors.New("sqlite: scan complete")

// outRow is one scanned row of the simple query path.
type outRow struct {
	rowid int64
	vals  []Value
}

func runQuery(q *selectQuery, tab *Table, scan scanFunc, reuse ...scanFunc) (*Rows, error) {
	// A scanner that reuses its value buffer is preferred when the caller
	// supplies one: rows that are kept are copied into an arena, so a scan of
	// many rows allocates a chunk at a time instead of a slice per row.
	scanFn := scan
	borrowed := false
	if len(reuse) > 0 && reuse[0] != nil {
		scanFn = reuse[0]
		borrowed = true
	}
	var keep *valueArena
	if borrowed {
		keep = &valueArena{}
	}
	// A small LIMIT with an ORDER BY keeps only the rows it needs while the
	// scan runs, so a full scan of a large table does not hold every row.
	var top *topRows
	// A bounded sort may only keep as many rows as the statement returns, but
	// DISTINCT drops rows after the sort, so a LIMIT over a DISTINCT query has to
	// sort every row.
	if keep := q.limit + q.offset; len(q.order) > 0 && q.limit >= 0 && keep > 0 && keep <= 4096 && !q.distinct {
		colls := make([]string, len(q.order))
		for k, o := range q.order {
			colls[k] = exprCollation(o.expr)
		}
		top = &topRows{keep: keep, order: q.order, colls: colls}
	}
	// A plain scan with a LIMIT needs only the rows it will return, so it stops
	// as soon as it has them. DISTINCT, ORDER BY and a reversed scan cannot.
	stopAt := -1
	if q.limit >= 0 && len(q.order) == 0 && !q.distinct && !q.count && !q.reverse {
		stopAt = q.limit + q.offset
	}
	var rows []outRow
	if err := scanFn(tab, func(rowid int64, vals []Value) error {
		// The scanners hand over a fresh value slice per row, so it is kept
		// without a copy.
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
			vals[tab.RowidAlias] = Int(rowid)
		}
		if q.where != nil {
			ok, err := q.where.eval(rowid, vals)
			if err != nil {
				return err
			}
			if !truth(ok) {
				return nil
			}
		}
		if top != nil {
			return top.add(rowid, vals, keep)
		}
		if keep != nil {
			vals = keep.copyOf(vals)
		}
		rows = append(rows, outRow{rowid: rowid, vals: vals})
		if stopAt >= 0 && len(rows) >= stopAt {
			return errScanDone
		}
		return nil
	}); err != nil && err != errScanDone {
		return nil, err
	}
	if top != nil {
		// The kept rows go through the ordinary order block below, so ties keep
		// their input order.
		rows = top.byInputOrder()
	}
	if len(q.order) > 0 {
		// The keys are evaluated once per row: a comparator that evaluated the
		// expressions would run them twice per comparison.
		keys := make([][]Value, len(rows))
		keyBuf := make([]Value, len(q.order)*len(rows))
		for i := range rows {
			if cap(keyBuf) >= len(q.order) {
				keys[i] = keyBuf[:len(q.order):len(q.order)]
				keyBuf = keyBuf[len(q.order):]
			} else {
				keys[i] = make([]Value, len(q.order))
			}
			for k, o := range q.order {
				v, err := o.expr.eval(rows[i].rowid, rows[i].vals)
				if err != nil {
					continue
				}
				keys[i][k] = v
			}
		}
		// The collations are fixed per term, so they are resolved once instead
		// of in every comparison.
		colls := make([]string, len(q.order))
		for k, o := range q.order {
			colls[k] = exprCollation(o.expr)
		}
		cmps := newOrderComps(q.order, colls)
		less := func(ai, bi int) bool {
			a, b := keys[ai], keys[bi]
			for k := range cmps {
				c := cmps[k].compare(a[k], b[k])
				if c == 0 {
					continue
				}
				return c < 0
			}
			return false
		}
		order := make([]int, len(rows))
		for i := range order {
			order[i] = i
		}
		// A small LIMIT keeps only the rows it needs: the sort then runs over
		// limit+offset rows instead of all of them. DISTINCT removes rows after
		// the sort, so a bounded sort would return too few.
		if keep := q.limit + q.offset; q.limit >= 0 && keep > 0 && keep < len(rows) && keep <= 4096 && !q.distinct {
			h := &rowOrderHeap{idx: order[:0], less: less}
			for i := range rows {
				if len(h.idx) < keep {
					h.idx = append(h.idx, i)
					if len(h.idx) == keep {
						heap.Init(h)
					}
					continue
				}
				if less(i, h.idx[0]) {
					h.idx[0] = i
					heap.Fix(h, 0)
				}
			}
			if len(h.idx) > 1 {
				sort.SliceStable(h.idx, func(x, y int) bool { return less(h.idx[x], h.idx[y]) })
			}
			order = h.idx
		} else if len(order) > 1 {
			sort.SliceStable(order, func(x, y int) bool { return less(order[x], order[y]) })
		}
		sorted := make([]outRow, len(order))
		for i, idx := range order {
			sorted[i] = rows[idx]
		}
		rows = sorted
	}
	if q.count {
		var data [][]Value
		if q.offset == 0 && (q.limit < 0 || q.limit > 0) {
			data = [][]Value{{Int(int64(len(rows)))}}
		}
		return &Rows{cols: []string{"count(*)"}, data: data}, nil
	}
	cols := make([]string, len(q.items))
	// SELECT of exactly the table columns in order projects the scanned row
	// directly, which avoids a value slice per row.
	direct := len(q.items) == len(tab.Columns)
	if direct {
		for i, it := range q.items {
			c, ok := it.expr.(*qcol)
			if !ok || c.idx != i || c.table != "" && !strings.EqualFold(c.table, tab.Name) {
				direct = false
				break
			}
		}
	}
	for i, it := range q.items {
		cols[i] = selectColumnName(q, it)
	}
	data := make([][]Value, 0, len(rows))
	for _, r := range rows {
		if direct {
			if len(r.vals) != len(q.items) {
				direct = false
			} else {
				data = append(data, r.vals)
				continue
			}
		}
		out := make([]Value, len(q.items))
		for i, it := range q.items {
			v, err := it.expr.eval(r.rowid, r.vals)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		data = append(data, out)
	}
	if q.distinct {
		data = dedupeRowsColl(data, selectCollations(q.items))
	}
	if q.reverse && len(q.order) == 0 {
		for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
			data[i], data[j] = data[j], data[i]
		}
	}
	if q.offset > 0 {
		if q.offset >= len(data) {
			data = nil
		} else {
			data = data[q.offset:]
		}
	}
	if q.limit >= 0 && q.limit < len(data) {
		data = data[:q.limit]
	}
	return &Rows{cols: cols, data: data}, nil
}

// ExecArgs runs Exec after substituting ? placeholders with SQL literals.
func (db *DB) ExecArgs(sql string, args ...any) (Result, error) {
	// Transaction control belongs to the connection, not to the statement's
	// parameters, so it goes to the statement dispatcher even while a transaction is
	// open. database/sql only ever reaches the engine through this entry point.
	if v := sqlTransactionVerb(sql); v != "" && len(args) == 0 {
		return db.Exec(sql)
	}
	if db.sqlTx != nil {
		return db.sqlTx.ExecArgs(sql, args...)
	}
	if paramInsertStatement(db, sql, args) {
		if res, ok, err := db.execParamInsert(sql, args); ok || err != nil {
			return res, err
		}
	}
	if paramDMLStatement(db, sql, args) {
		if res, ok, err := db.execParamDML(sql, args); ok || err != nil {
			return res, err
		}
	}
	bound, err := bindArgs(sql, args)
	if err != nil {
		return Result{}, err
	}
	return db.Exec(bound)
}

// QueryArgs runs Query after substituting ? placeholders.
func (db *DB) QueryArgs(query string, args ...any) (*Rows, error) {
	return db.Query(query, args...)
}

func bindArgs(query string, args []any) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	refs := scanParamRefs(query)
	if len(refs) == 0 {
		return "", fmt.Errorf("sqlite: %d arguments for 0 placeholders", len(args))
	}
	var b strings.Builder
	last := 0
	max := 0
	for _, r := range refs {
		if r.idx > max {
			max = r.idx
		}
	}
	if max > len(args) {
		return "", fmt.Errorf("sqlite: not enough arguments")
	}
	for _, r := range refs {
		b.WriteString(query[last:r.start])
		lit, err := sqlLiteral(args[r.idx-1])
		if err != nil {
			return "", err
		}
		b.WriteString(lit)
		last = r.end
	}
	b.WriteString(query[last:])
	if max != len(args) {
		return "", fmt.Errorf("sqlite: %d arguments for %d placeholders", len(args), max)
	}
	return b.String(), nil
}

func sqlLiteral(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.FormatInt(int64(x), 10), nil
	case int8:
		return strconv.FormatInt(int64(x), 10), nil
	case int16:
		return strconv.FormatInt(int64(x), 10), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'", nil
	case []byte:
		return "X'" + hex.EncodeToString(x) + "'", nil
	case time.Time:
		return "'" + x.Format(time.RFC3339Nano) + "'", nil
	case Value:
		return quoteValue(x), nil
	}
	return "", fmt.Errorf("sqlite: unsupported argument type %T", v)
}

// ---------------------------------------------------------------------------
// a small SELECT parser and expression evaluator

type fromItem struct {
	schema     string
	table      string
	alias      string
	subquery   string
	on         qexpr
	left       bool
	right      bool
	full       bool
	natural    bool
	using      []string
	indexedBy  string
	notIndexed bool
	funcName   string
	funcArgs   []qexpr
}

type selectQuery struct {
	table            string
	fullColumnNames  bool
	shortColumnNames bool
	windows          map[string]windowSpec
	from             []fromItem
	items            []selectItem
	count            bool
	distinct         bool
	where            qexpr
	group            []qexpr
	having           qexpr
	order            []orderTerm
	limit            int
	offset           int
	reverse          bool
	corr             []corrSub
}

type selectItem struct {
	name  string
	label string
	expr  qexpr
}

type orderTerm struct {
	expr       qexpr
	desc       bool
	nullsSet   bool
	nullsFirst bool
}

type qexpr interface {
	eval(rowid int64, vals []Value) (Value, error)
}

type qcol struct {
	table     string
	name      string
	idx       int // -1 means rowid, -2 means unresolved, -5 means fts rank
	coll      string
	qualified bool
	rankTable string
	ftsRank   *ftsAuxSpec
}

func (e *qcol) eval(rowid int64, vals []Value) (Value, error) {
	if e.ftsRank != nil {
		spec := e.ftsRank
		cols := ftsRowColumns(vals, spec.offset, spec.width, spec.tok)
		return ftsBM25(spec, cols, nil), nil
	}
	if e.idx == -2 {
		return Value{}, fmt.Errorf("%w: unresolved column %s", ErrNoTable, e.name)
	}
	if e.idx < 0 {
		return Int(rowid), nil
	}
	if e.idx >= len(vals) {
		return Null(), nil
	}
	return vals[e.idx], nil
}

type aggExpr struct {
	db       *DB
	name     string
	arg      qexpr
	arg2     qexpr
	sep      qexpr
	filter   qexpr
	order    []orderTerm
	star     bool
	distinct bool
}

func (e *aggExpr) eval(int64, []Value) (Value, error) {
	return Value{}, fmt.Errorf("%w: aggregate %s outside a group", ErrSyntax, e.name)
}

type whenClause struct {
	when qexpr
	then qexpr
}

type qcase struct {
	base  qexpr
	whens []whenClause
	els   qexpr
}

func (e *qcase) eval(rowid int64, vals []Value) (Value, error) {
	var base Value
	var err error
	if e.base != nil {
		base, err = e.base.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
	}
	for _, w := range e.whens {
		v, err := w.when.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		match := false
		if e.base != nil {
			match = compareValues(base, v) == 0
		} else {
			match = v.Kind != KindNull && truth(v)
		}
		if match {
			return w.then.eval(rowid, vals)
		}
	}
	if e.els != nil {
		return e.els.eval(rowid, vals)
	}
	return Null(), nil
}

type windowFrameBound struct {
	kind int // 0 current, 1 preceding, 2 following, 3 unbounded preceding, 4 unbounded following
	off  int
}

type windowFrame struct {
	mode    string
	start   windowFrameBound
	end     windowFrameBound
	exclude string
}

type windowSpec struct {
	partition []qexpr
	order     []orderTerm
	frame     *windowFrame
}

type windowExpr struct {
	db       *DB
	name     string
	args     []qexpr
	filter   qexpr
	star     bool
	spec     windowSpec
	specName string
}

func (e *windowExpr) eval(int64, []Value) (Value, error) {
	return Value{}, fmt.Errorf("%w: window function outside SELECT", ErrUnsupported)
}

// isComparisonOp reports whether an operator compares two values, where SQLite
// applies comparison affinity.
func isComparisonOp(op string) bool {
	switch op {
	case "=", "==", "!=", "<>", "<", "<=", ">", ">=", "IS", "IS NOT",
		"IS DISTINCT FROM", "IS NOT DISTINCT FROM":
		return true
	}
	return false
}

type qlike struct {
	left          qexpr
	pattern       qexpr
	escape        qexpr
	glob          bool
	not           bool
	caseSensitive bool
}

func (e *qlike) eval(rowid int64, vals []Value) (Value, error) {
	l, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	p, err := e.pattern.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if l.Kind == KindNull || p.Kind == KindNull {
		return Null(), nil
	}
	esc := byte(0)
	if e.escape != nil {
		v, err := e.escape.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		if v.Kind == KindNull {
			return Null(), nil
		}
		s := v.Text(EncUTF8)
		if s != "" {
			esc = s[0]
		}
	}
	ok := globMatchLikeCase(valueString(l), valueString(p), esc, e.glob, e.caseSensitive)
	if e.not {
		ok = !ok
	}
	return boolValue(ok), nil
}

type qbetween struct {
	left, lo, hi qexpr
	not          bool
	leftAff      affinity
	loAff        affinity
	hiAff        affinity
	cmpLo        affinity
	cmpHi        affinity
}

func (e *qbetween) eval(rowid int64, vals []Value) (Value, error) {
	l, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	lo, err := e.lo.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	hi, err := e.hi.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if l.Kind == KindNull || lo.Kind == KindNull || hi.Kind == KindNull {
		return Null(), nil
	}
	cl := l
	if e.cmpLo != affNone && e.leftAff != e.cmpLo {
		cl = applyAffinityValue(cl, e.cmpLo)
	}
	if e.cmpLo != affNone && e.loAff != e.cmpLo {
		lo = applyAffinityValue(lo, e.cmpLo)
	}
	ch := l
	if e.cmpHi != affNone && e.leftAff != e.cmpHi {
		ch = applyAffinityValue(ch, e.cmpHi)
	}
	if e.cmpHi != affNone && e.hiAff != e.cmpHi {
		hi = applyAffinityValue(hi, e.cmpHi)
	}
	ok := compareCollated(cl, lo, exprCollation(e.left)) >= 0 && compareCollated(ch, hi, exprCollation(e.left)) <= 0
	if e.not {
		ok = !ok
	}
	return boolValue(ok), nil
}

func valueString(v Value) string {
	switch v.Kind {
	case KindText, KindBlob:
		return v.Text(EncUTF8)
	case KindInt:
		return strconv.FormatInt(v.Int, 10)
	case KindFloat:
		return formatRealText(v.Float)
	}
	return ""
}

func globMatchLike(s, p string, escape byte, glob bool) bool {
	return globMatchLikeCase(s, p, escape, glob, false)
}

// globMatchLikeCase matches text against a LIKE or GLOB pattern. It walks bytes
// with a single backtrack point, so a pattern like '%a%a%a' over a long text
// neither allocates two rune slices nor backtracks exponentially: the old
// recursive matcher did both.
func globMatchLikeCase(s, p string, escape byte, glob bool, caseSensitive bool) bool {
	fold := !caseSensitive
	star, starText, starWant := -1, 0, -1
	i, j := 0, 0
	isStar := func(c byte) bool {
		if glob {
			return c == '*'
		}
		return c == '%'
	}
	for {
		if j < len(p) {
			ok, ni, nj := likeItem(p, j, s, i, escape, glob, fold)
			if ok {
				i, j = ni, nj
				continue
			}
			if isStar(p[j]) {
				// Remember where to resume if the rest of the pattern fails.
				star, starText = j+1, i
				starWant = likeSkipByte(p, star, escape, glob)
				j++
				if starWant >= 0 {
					// A literal follows the wildcard, so jump to its next
					// occurrence instead of trying every position.
					next := likeFindByte(s, i, byte(starWant), fold)
					if next < 0 {
						return false
					}
					i, starText = next, next
				}
				continue
			}
		}
		if j >= len(p) && i >= len(s) {
			return true
		}
		if star < 0 {
			return false
		}
		if starText >= len(s) {
			// The text is exhausted: only trailing wildcards may remain, and an
			// escape with nothing to escape fails like any other item.
			k := star
			for k < len(p) && isStar(p[k]) {
				k++
			}
			if k < len(p) {
				return false
			}
			return true
		}
		if starWant >= 0 {
			next := likeFindByte(s, starText+1, byte(starWant), fold)
			if next < 0 {
				return false
			}
			i, j, starText = next, star, next
			continue
		}
		// Let the wildcard swallow one more character and retry the tail.
		starText += runeLen(s[starText:])
		i, j = starText, star
	}
}

// likeSkipByte returns the ASCII byte a wildcard can jump to, or -1 when the
// item after it is a wildcard or a multi-byte character.
func likeSkipByte(p string, j int, escape byte, glob bool) int {
	if j >= len(p) {
		return -1
	}
	c := p[j]
	if escape != 0 && c == escape {
		return -1
	}
	if glob {
		switch c {
		case '*', '?', '[':
			return -1
		}
	} else {
		switch c {
		case '%', '_':
			return -1
		}
	}
	if c >= utf8.RuneSelf {
		return -1
	}
	return int(c)
}

// likeFindByte returns the offset of the first want in s at or after from,
// folding ASCII case when asked, or -1.
func likeFindByte(s string, from int, want byte, fold bool) int {
	if from >= len(s) {
		return -1
	}
	best := -1
	if i := strings.IndexByte(s[from:], want); i >= 0 {
		best = from + i
	}
	if !fold {
		return best
	}
	other := want
	switch {
	case want >= 'A' && want <= 'Z':
		other = want + ('a' - 'A')
	case want >= 'a' && want <= 'z':
		other = want - ('a' - 'A')
	default:
		return best
	}
	if i := strings.IndexByte(s[from:], other); i >= 0 && (best < 0 || from+i < best) {
		best = from + i
	}
	return best
}

// likeItem tries to match one pattern item at j against the text at i. It
// reports whether it matched and where both sides continue. ASCII takes a byte
// path and anything else decodes runes, because LIKE and GLOB count characters.
func likeItem(p string, j int, s string, i int, escape byte, glob, fold bool) (bool, int, int) {
	c := p[j]
	if escape != 0 && c == escape && j+1 < len(p) {
		// The escaped character is a literal, whatever it is.
		nj := j + 1 + runeLen(p[j+1:])
		if i >= len(s) {
			return false, i, j
		}
		if runeEqualStart(s, i, p[j+1:], fold) {
			return true, i + charLen(s, i), nj
		}
		return false, i, j
	}
	if c >= utf8.RuneSelf || i < len(s) && s[i] >= utf8.RuneSelf {
		// A multi-byte character on either side: fall back to runes.
		return likeItemRunes(p, j, s, i, escape, glob, fold)
	}
	if glob {
		switch c {
		case '*':
			return false, i, j
		case '?':
			if i >= len(s) {
				return false, i, j
			}
			return true, i + charLen(s, i), j + 1
		case '[':
			return likeItemClass(p, j, s, i)
		}
		if i < len(s) && likeByteEqual(s[i], c, false) {
			return true, i + 1, j + 1
		}
		return false, i, j
	}
	switch c {
	case '%':
		return false, i, j
	case '_':
		if i >= len(s) {
			return false, i, j
		}
		return true, i + charLen(s, i), j + 1
	}
	if i < len(s) && likeByteEqual(s[i], c, fold) {
		return true, i + 1, j + 1
	}
	return false, i, j
}

// likeItemRunes is likeItem for a multi-byte pattern item or text.
func likeItemRunes(p string, j int, s string, i int, escape byte, glob, fold bool) (bool, int, int) {
	c := p[j]
	pc, pn := utf8.DecodeRuneInString(p[j:])
	if pc == utf8.RuneError && pn <= 1 {
		pc, pn = rune(c), 1
	}
	if escape != 0 && c == escape && j+1 < len(p) {
		nj := j + 1 + runeLen(p[j+1:])
		if i >= len(s) {
			return false, i, j
		}
		if runeEqualStart(s, i, p[j+1:], fold) {
			return true, i + charLen(s, i), nj
		}
		return false, i, j
	}
	if glob {
		switch c {
		case '?':
			if i >= len(s) {
				return false, i, j
			}
			return true, i + charLen(s, i), j + 1
		case '[':
			return likeItemClass(p, j, s, i)
		}
		if i < len(s) && runeEqualStart(s, i, p[j:], false) {
			return true, i + charLen(s, i), j + pn
		}
		return false, i, j
	}
	switch c {
	case '_':
		if i >= len(s) {
			return false, i, j
		}
		return true, i + charLen(s, i), j + 1
	}
	if i < len(s) && runeEqualStart(s, i, p[j:], fold) {
		return true, i + charLen(s, i), j + pn
	}
	return false, i, j
}

// likeItemClass matches one GLOB [...] class at j. An unterminated class is a
// literal '['.
func likeItemClass(p string, j int, s string, i int) (bool, int, int) {
	k, neg, found := j+1, false, false
	if k < len(p) && (p[k] == '^' || p[k] == '!') {
		neg = true
		k++
	}
	for k < len(p) && p[k] != ']' {
		if k+2 < len(p) && p[k+1] == '-' && p[k+2] != ']' {
			if i < len(s) {
				r := textRuneAt(s, i)
				lo := textRuneAt(p, k)
				hi := textRuneAt(p, k+2)
				if r >= lo && r <= hi {
					found = true
				}
			}
			k += 1 + runeLen(p[k+1:]) + runeLen(p[k+2:])
			continue
		}
		if i < len(s) && runeEqualStart(s, i, p[k:], false) {
			found = true
		}
		k += runeLen(p[k:])
	}
	if k >= len(p) {
		if i < len(s) && s[i] == '[' {
			return true, i + 1, j + 1
		}
		return false, i, j
	}
	if i >= len(s) {
		return false, i, j
	}
	return found != neg, i + charLen(s, i), k + 1
}

// likeByteEqual compares two bytes, folding ASCII case when asked.
func likeByteEqual(a, b byte, fold bool) bool {
	if a == b {
		return true
	}
	if !fold {
		return false
	}
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == b
}

// charLen returns the length in bytes of the character at s[i].
func charLen(s string, i int) int {
	if s[i] < utf8.RuneSelf {
		return 1
	}
	return runeLen(s[i:])
}

// textRuneAt decodes the rune at s[i], treating an invalid byte as itself so a
// class range still makes progress.
func textRuneAt(s string, i int) rune {
	r, n := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && n <= 1 {
		return rune(s[i])
	}
	return r
}

// runeLen returns the length of the first rune of s, which is 1 for an invalid
// sequence so the matcher always advances.
func runeLen(s string) int {
	if s == "" {
		return 0
	}
	r, n := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && n <= 1 {
		return 1
	}
	return n
}

// runeEqualStart reports whether the first rune of a equals the first rune of
// b, folding ASCII case when asked.
func runeEqualStart(a string, ai int, b string, fold bool) bool {
	ra, na := utf8.DecodeRuneInString(a[ai:])
	if ra == utf8.RuneError && na <= 1 {
		ra = rune(a[ai])
	}
	rb, nb := utf8.DecodeRuneInString(b)
	if rb == utf8.RuneError && nb <= 1 {
		rb = rune(b[0])
	}
	return runeEqual(ra, rb, fold)
}

func runeEqual(a, b rune, fold bool) bool {
	if a == b {
		return true
	}
	if !fold {
		return false
	}
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == b
}

type funcExpr struct {
	name     string
	args     []qexpr
	db       *DB
	ftsTable string
	ftsAux   *ftsAuxSpec
	// offTab and offCol locate the column argument of sqlite_offset.
	offTab *Table
	offCol int
	offOK  bool
}

func (e *funcExpr) eval(rowid int64, vals []Value) (Value, error) {
	if e.ftsAux != nil {
		return e.evalFTSAux(rowid, vals)
	}
	if strings.EqualFold(e.name, "sqlite_offset") {
		if !e.offOK || e.db == nil {
			// A value that is not a column of a table has no file offset.
			return Null(), nil
		}
		off, ok, err := e.db.payloadFileOffset(e.offTab, rowid)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return Null(), nil
		}
		return Int(off), nil
	}
	if e.db != nil {
		switch strings.ToLower(e.name) {
		case "changes":
			return Int(e.db.changes), nil
		case "total_changes":
			return Int(e.db.totalChanges), nil
		case "last_insert_rowid":
			return Int(e.db.lastRowid), nil
		}
	}
	args := make([]Value, len(e.args))
	for i, a := range e.args {
		v, err := a.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		args[i] = v
	}
	if e.db != nil {
		switch strings.ToLower(e.name) {
		case "sha1_query", "sha3_query":
			return e.db.hashQueryFunction(strings.ToLower(e.name), args)
		case "rtreecheck":
			// The check reads the table's shadow b-trees, which a plain value
			// function cannot reach.
			if len(args) != 1 {
				return Value{}, fmt.Errorf("%w: wrong number of arguments to function rtreecheck()", ErrSyntax)
			}
			return e.db.rtreeCheck(valueString(args[0]))
		}
	}
	if e.db != nil {
		if fn, ok, badArity := e.db.lookupFunction(e.name, len(args)); ok {
			return fn(args)
		} else if badArity {
			return Value{}, fmt.Errorf("%w: wrong number of arguments to function %s()", ErrSyntax, e.name)
		}
	}
	return evalSimpleFunc(e.name, args)
}

type qlit struct {
	v Value
	// text is the source token of a numeric literal, which decides whether a
	// negation folds to the smallest integer (see the unary minus).
	text string
}

func (e *qlit) eval(int64, []Value) (Value, error) { return e.v, nil }

type qnot struct{ e qexpr }

func (e *qnot) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if v.Kind == KindNull {
		return Null(), nil
	}
	return boolValue(!truth(v)), nil
}

type qneg struct{ e qexpr }

func (e *qneg) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if v.Kind == KindNull {
		return Null(), nil
	}
	v = arithmeticNumber(v)
	if v.Kind == KindInt {
		return Int(-v.Int), nil
	}
	if v.Kind == KindFloat {
		return Float(-v.Float), nil
	}
	return Int(0), nil
}

type qmatches struct {
	left      qexpr
	pattern   qexpr
	relOffset int
	relWidth  int
	hidesText bool
	valid     bool
	tok       *ftsTokenizer
	cols      []string
	// tokens replaces the values of the row when the relation has no text: its
	// hidden value is a synthesised stand-in, and the real tokens come from the
	// index.
	tokens map[int64][][]string
}

func (e *qmatches) eval(rowid int64, vals []Value) (Value, error) {
	pv, err := e.pattern.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if pv.Kind == KindNull {
		return Null(), nil
	}
	if !e.valid {
		return Value{}, fmt.Errorf("%w: MATCH is not available here", ErrSyntax)
	}
	tk := e.tok
	if tk == nil {
		tk = ftsDefaultTokenizer()
	}
	var doc [][]string
	if e.tokens != nil {
		// The relation of a table with no text puts the document id last.
		id := rowid
		if len(vals) > 0 && vals[len(vals)-1].Kind == KindInt {
			id = vals[len(vals)-1].Int
		}
		doc = e.tokens[id]
	}
	if doc == nil {
		base := e.relOffset
		if e.hidesText {
			base += e.relWidth
		}
		doc = make([][]string, e.relWidth)
		for i := 0; i < e.relWidth; i++ {
			if j := base + i; j < len(vals) {
				doc[i] = tk.words(funcBytesText(vals[j]))
			}
		}
	}
	q, err := parseFTSQueryCols(pv.Text(EncUTF8), tk, e.cols)
	if err != nil {
		return Value{}, err
	}
	return boolValue(ftsMatchQuery(q, doc)), nil
}

// qrow is a parenthesised list of two or more expressions, the row value
// form. It has no value of its own: only a comparison or an IN list can use
// it.
type qrow struct {
	items []qexpr
}

func (r *qrow) eval(rowid int64, vals []Value) (Value, error) {
	return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
}

// compareRows compares two row values. The operator follows scalar
// comparison; = and <> combine the per column results, the ordering operators
// compare lexicographically.
func compareRows(op string, left, right []qexpr, rowid int64, vals []Value) (Value, error) {
	if len(left) != len(right) {
		return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
	}
	lv := make([]Value, len(left))
	rv := make([]Value, len(right))
	for i := range left {
		v, err := left[i].eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		lv[i] = v
		w, err := right[i].eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		rv[i] = w
	}
	return compareRowValues(op, lv, rv)
}

// compareRowValues applies the scalar comparison rules to two equal width
// tuples.
func compareRowValues(op string, left, right []Value) (Value, error) {
	if len(left) != len(right) {
		return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
	}
	switch op {
	case "=", "==", "<>", "!=":
		sawNull := false
		for i := range left {
			a, b := left[i], right[i]
			if a.Kind == KindNull || b.Kind == KindNull {
				sawNull = true
				continue
			}
			if compareCollated(a, b, "") != 0 {
				if op == "=" || op == "==" {
					return Int(0), nil
				}
				return Int(1), nil
			}
		}
		if sawNull {
			return Null(), nil
		}
		if op == "=" || op == "==" {
			return Int(1), nil
		}
		return Int(0), nil
	}
	for i := range left {
		a, b := left[i], right[i]
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null(), nil
		}
		c := compareCollated(a, b, "")
		if c != 0 {
			var res bool
			switch op {
			case "<", "<=":
				res = c < 0
			case ">", ">=":
				res = c > 0
			default:
				return Value{}, fmt.Errorf("%w: row value with %s", ErrSyntax, op)
			}
			return boolValue(res), nil
		}
	}
	return boolValue(op == "<=" || op == ">="), nil
}

// binKind is the operator of a qbin, decided once from its text so the per-row
// evaluation switches on a small integer instead of comparing strings.
type binKind uint8

const (
	binUnknown binKind = iota
	binAnd
	binOr
	binIs
	binIsNot
	binIsDistinct
	binIsNotDistinct
	binEq
	binNe
	binLt
	binLe
	binGt
	binGe
)

func binKindOf(op string) binKind {
	switch op {
	case "AND":
		return binAnd
	case "OR":
		return binOr
	case "IS":
		return binIs
	case "IS NOT":
		return binIsNot
	case "IS DISTINCT FROM":
		return binIsDistinct
	case "IS NOT DISTINCT FROM":
		return binIsNotDistinct
	case "=", "==":
		return binEq
	case "!=", "<>":
		return binNe
	case "<":
		return binLt
	case "<=":
		return binLe
	case ">":
		return binGt
	case ">=":
		return binGe
	}
	return binUnknown
}

func newBin(op string, left, right qexpr) *qbin {
	return &qbin{op: op, kind: binKindOf(op), left: left, right: right}
}

type qbin struct {
	op   string
	kind binKind
	// coll is the comparison's collation, resolved on the first evaluation because it
	// needs the resolved column declarations.
	coll     string
	collSet  bool
	left     qexpr
	right    qexpr
	cmpAff   affinity
	leftAff  affinity
	rightAff affinity
}

// collation returns the comparison collation of the two operands.
func (e *qbin) collation() string {
	if !e.collSet {
		e.collSet = true
		e.coll = exprCollation(e.left)
		if e.coll == "" {
			e.coll = exprCollation(e.right)
		}
	}
	return e.coll
}

func (e *qbin) eval(rowid int64, vals []Value) (Value, error) {
	if e.kind == binUnknown {
		e.kind = binKindOf(e.op)
	}
	if lr, ok := e.left.(*qrow); ok {
		rr, rok := e.right.(*qrow)
		if !rok {
			return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
		}
		return compareRows(e.op, lr.items, rr.items, rowid, vals)
	}
	if _, ok := e.right.(*qrow); ok {
		return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
	}
	a, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	switch e.kind {
	case binAnd:
		if a.Kind != KindNull && !truth(a) {
			return Int(0), nil
		}
		b, err := e.right.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		if b.Kind != KindNull && !truth(b) || a.Kind == KindNull && b.Kind != KindNull && !truth(b) {
			return Int(0), nil
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null(), nil
		}
		return Int(1), nil
	case binOr:
		if a.Kind != KindNull && truth(a) {
			return Int(1), nil
		}
		b, err := e.right.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		if b.Kind != KindNull && truth(b) {
			return Int(1), nil
		}
		if a.Kind == KindNull || b.Kind == KindNull {
			return Null(), nil
		}
		return Int(0), nil
	}
	b, err := e.right.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if e.cmpAff != affNone {
		if e.leftAff != e.cmpAff {
			a = applyAffinityValue(a, e.cmpAff)
		}
		if e.rightAff != e.cmpAff {
			b = applyAffinityValue(b, e.cmpAff)
		}
	}
	// Two integers compare and combine without the generic value machinery, which is
	// what most WHERE clauses and join conditions hold.
	if a.Kind == KindInt && b.Kind == KindInt {
		switch e.kind {
		case binEq:
			return boolValue(a.Int == b.Int), nil
		case binNe:
			return boolValue(a.Int != b.Int), nil
		case binLt:
			return boolValue(a.Int < b.Int), nil
		case binLe:
			return boolValue(a.Int <= b.Int), nil
		case binGt:
			return boolValue(a.Int > b.Int), nil
		case binGe:
			return boolValue(a.Int >= b.Int), nil
		case binIs:
			return boolValue(a.Int == b.Int), nil
		case binIsNot:
			return boolValue(a.Int != b.Int), nil
		case binIsDistinct:
			return boolValue(a.Int != b.Int), nil
		case binIsNotDistinct:
			return boolValue(a.Int == b.Int), nil
		}
	}
	switch e.kind {
	case binIsDistinct, binIsNotDistinct:
		distinct := false
		if a.Kind == KindNull || b.Kind == KindNull {
			distinct = a.Kind != b.Kind
		} else {
			distinct = compareCollated(a, b, e.collation()) != 0
		}
		if e.kind == binIsNotDistinct {
			distinct = !distinct
		}
		return boolValue(distinct), nil
	case binIs, binIsNot:
		same := true
		if a.Kind == KindNull || b.Kind == KindNull {
			same = a.Kind == b.Kind
		} else {
			same = compareCollated(a, b, e.collation()) == 0
		}
		if e.kind == binIsNot {
			same = !same
		}
		return boolValue(same), nil
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		// A comparison with NULL is NULL, not false.
		return Null(), nil
	}
	c := compareCollated(a, b, e.collation())
	switch e.kind {
	case binEq:
		return boolValue(c == 0), nil
	case binNe:
		return boolValue(c != 0), nil
	case binLt:
		return boolValue(c < 0), nil
	case binLe:
		return boolValue(c <= 0), nil
	case binGt:
		return boolValue(c > 0), nil
	case binGe:
		return boolValue(c >= 0), nil
	}
	return Value{}, fmt.Errorf("%w: operator %s", ErrSyntax, e.op)
}

type qbit struct {
	op    string
	left  qexpr
	right qexpr
}

func (e *qbit) eval(rowid int64, vals []Value) (Value, error) {
	a, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	b, err := e.right.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null(), nil
	}
	ai := castIntegerValue(a)
	bi := castIntegerValue(b)
	switch e.op {
	case "&":
		return Int(ai & bi), nil
	case "|":
		return Int(ai | bi), nil
	case "<<":
		return Int(shiftBits(ai, bi, true)), nil
	case ">>":
		return Int(shiftBits(ai, bi, false)), nil
	}
	return Value{}, fmt.Errorf("%w: bitwise %s", ErrSyntax, e.op)
}

func shiftBits(v, n int64, left bool) int64 {
	if n < 0 {
		if n == math.MinInt64 {
			n = 64
		} else {
			n = -n
		}
		left = !left
	}
	if n >= 64 {
		if left {
			return 0
		}
		if v < 0 {
			return -1
		}
		return 0
	}
	if left {
		return v << uint(n)
	}
	return v >> uint(n)
}

type qbitnot struct{ e qexpr }

func (e *qbitnot) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if v.Kind == KindNull {
		return Null(), nil
	}
	return Int(^castIntegerValue(v)), nil
}

type qconcat struct {
	left  qexpr
	right qexpr
}

func (e *qconcat) eval(rowid int64, vals []Value) (Value, error) {
	a, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	b, err := e.right.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null(), nil
	}
	return Text(funcBytesText(a) + funcBytesText(b)), nil
}

// arithKind is the operator of a qarith, decided once from its text.
type arithKind uint8

const (
	arithUnknown arithKind = iota
	arithAdd
	arithSub
	arithMul
	arithDiv
	arithMod
)

func arithKindOf(op string) arithKind {
	switch op {
	case "+":
		return arithAdd
	case "-":
		return arithSub
	case "*":
		return arithMul
	case "/":
		return arithDiv
	case "%":
		return arithMod
	}
	return arithUnknown
}

type qarith struct {
	op    string
	kind  arithKind
	left  qexpr
	right qexpr
}

func (e *qarith) eval(rowid int64, vals []Value) (Value, error) {
	if e.kind == arithUnknown {
		e.kind = arithKindOf(e.op)
	}
	a, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	b, err := e.right.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if a.Kind == KindNull || b.Kind == KindNull {
		return Null(), nil
	}
	// Two integers take the direct path, which is what counters, offsets and ids do.
	if a.Kind == KindInt && b.Kind == KindInt {
		switch e.kind {
		case arithAdd:
			return Int(a.Int + b.Int), nil
		case arithSub:
			return Int(a.Int - b.Int), nil
		case arithMul:
			return Int(a.Int * b.Int), nil
		case arithDiv:
			if b.Int == 0 {
				return Null(), nil
			}
			if a.Int == math.MinInt64 && b.Int == -1 {
				return Float(float64(a.Int) / float64(b.Int)), nil
			}
			return Int(a.Int / b.Int), nil
		case arithMod:
			if b.Int == 0 {
				return Null(), nil
			}
			if b.Int == -1 {
				return Int(0), nil
			}
			return Int(a.Int % b.Int), nil
		}
	}
	a = arithmeticNumber(a)
	b = arithmeticNumber(b)
	if e.kind == arithDiv || e.kind == arithMod {
		bf, _ := valueFloat(b)
		if bf == 0 {
			return Null(), nil
		}
	}
	ai, aInt := arithInt(a)
	bi, bInt := arithInt(b)
	if aInt && bInt {
		switch e.kind {
		case arithAdd:
			return Int(ai + bi), nil
		case arithSub:
			return Int(ai - bi), nil
		case arithMul:
			return Int(ai * bi), nil
		case arithDiv:
			return Int(ai / bi), nil
		case arithMod:
			if bi == 0 {
				return Null(), nil
			}
			return Int(ai % bi), nil
		}
	}
	af, _ := valueFloat(a)
	bf, _ := valueFloat(b)
	switch e.kind {
	case arithAdd:
		return Float(af + bf), nil
	case arithSub:
		return Float(af - bf), nil
	case arithMul:
		return Float(af * bf), nil
	case arithDiv:
		return Float(af / bf), nil
	case arithMod:
		bi64 := int64(bf)
		if bi64 == 0 {
			return Null(), nil
		}
		return Float(float64(int64(af) % bi64)), nil
	}
	return Value{}, fmt.Errorf("%w: arithmetic %s", ErrSyntax, e.op)
}

func arithmeticNumber(v Value) Value {
	if v.Kind != KindText && v.Kind != KindBlob {
		return v
	}
	s := strings.TrimSpace(string(v.Bytes))
	n := numericPrefixLen(s)
	if n == 0 {
		return Int(0)
	}
	txt := s[:n]
	if strings.ContainsAny(txt, ".eE") {
		f, err := strconv.ParseFloat(txt, 64)
		if err != nil {
			return Int(0)
		}
		return Float(f)
	}
	i, err := strconv.ParseInt(txt, 10, 64)
	if err == nil {
		return Int(i)
	}
	f, err := strconv.ParseFloat(txt, 64)
	if err != nil {
		return Int(0)
	}
	return Float(f)
}

func arithInt(v Value) (int64, bool) {
	switch v.Kind {
	case KindInt:
		return v.Int, true
	case KindFloat:
		if v.Float == math.Trunc(v.Float) && v.Float >= math.MinInt64 && v.Float <= math.MaxInt64 {
			return int64(v.Float), false
		}
		return 0, false
	case KindText:
		n, err := strconv.ParseInt(strings.TrimSpace(string(v.Bytes)), 10, 64)
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

type inExpr struct {
	left    qexpr
	list    []qexpr
	not     bool
	leftAff affinity
	cmps    []affinity
}

func (e *inExpr) eval(rowid int64, vals []Value) (Value, error) {
	if lr, ok := e.left.(*qrow); ok {
		lv := make([]Value, len(lr.items))
		for i, it := range lr.items {
			v, err := it.eval(rowid, vals)
			if err != nil {
				return Value{}, err
			}
			lv[i] = v
		}
		sawNull := false
		for _, item := range e.list {
			// A correlated IN subquery contributes one blob that holds the
			// encoded result rows.
			if c, ok := item.(*qcol); ok && strings.HasPrefix(c.name, "__corrin_") {
				bv, err := c.eval(rowid, vals)
				if err != nil {
					return Value{}, err
				}
				if bv.Kind != KindBlob {
					continue
				}
				list, err := DecodeRecord(bv.Bytes)
				if err != nil {
					return Value{}, err
				}
				for _, el := range list {
					if el.Kind != KindBlob {
						return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
					}
					rec, err := DecodeRecord(el.Bytes)
					if err != nil {
						return Value{}, err
					}
					if len(rec) != len(lv) {
						return Value{}, fmt.Errorf("%w: sub-select returns %d columns - expected %d", ErrSyntax, len(rec), len(lv))
					}
					v, err := compareRowValues("=", lv, rec)
					if err != nil {
						return Value{}, err
					}
					if v.Kind == KindNull {
						sawNull = true
						continue
					}
					if v.Int != 0 {
						return boolValue(!e.not), nil
					}
				}
				continue
			}
			var v Value
			if rr, rok := item.(*qrow); rok {
				v2, err := compareRows("=", lr.items, rr.items, rowid, vals)
				if err != nil {
					return Value{}, err
				}
				v = v2
			} else {
				// An IN subquery encodes each result row as a record blob.
				rv, err := item.eval(rowid, vals)
				if err != nil {
					return Value{}, err
				}
				if rv.Kind != KindBlob {
					return Value{}, fmt.Errorf("%w: row value misused", ErrSyntax)
				}
				rec, err := DecodeRecord(rv.Bytes)
				if err != nil {
					return Value{}, err
				}
				if len(rec) != len(lv) {
					return Value{}, fmt.Errorf("%w: sub-select returns %d columns - expected %d", ErrSyntax, len(rec), len(lv))
				}
				v2, err := compareRowValues("=", lv, rec)
				if err != nil {
					return Value{}, err
				}
				v = v2
			}
			if v.Kind == KindNull {
				sawNull = true
				continue
			}
			if v.Int != 0 {
				return boolValue(!e.not), nil
			}
		}
		if sawNull {
			return Null(), nil
		}
		return boolValue(e.not), nil
	}
	l, err := e.left.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	if l.Kind == KindNull {
		return Null(), nil
	}
	sawNull := false
	for i, item := range e.list {
		if c, ok := item.(*qcol); ok && strings.HasPrefix(c.name, "__corrin_") {
			v, err := c.eval(rowid, vals)
			if err != nil {
				return Value{}, err
			}
			if v.Kind == KindBlob {
				list, err := DecodeRecord(v.Bytes)
				if err != nil {
					return Value{}, err
				}
				for _, lv := range list {
					if lv.Kind == KindNull {
						sawNull = true
						continue
					}
					if compareCollated(l, lv, exprCollation(e.left)) == 0 {
						return boolValue(!e.not), nil
					}
				}
			}
			continue
		}
		v, err := item.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		if v.Kind == KindNull {
			sawNull = true
			continue
		}
		lv := l
		if i < len(e.cmps) && e.cmps[i] != affNone {
			if e.leftAff != e.cmps[i] {
				lv = applyAffinityValue(lv, e.cmps[i])
			}
			if exprAffinity(item, nil) != e.cmps[i] {
				v = applyAffinityValue(v, e.cmps[i])
			}
		}
		if compareCollated(lv, v, exprCollation(e.left)) == 0 {
			return boolValue(!e.not), nil
		}
	}
	if sawNull {
		return Null(), nil
	}
	return boolValue(e.not), nil
}

type qisnull struct {
	not bool
	e   qexpr
}

type qisbool struct {
	e    qexpr
	want bool
}

func (e *qisbool) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	ok := v.Kind != KindNull && truth(v) == e.want
	return boolValue(ok), nil
}

func (e *qisnull) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	ok := v.Kind == KindNull
	if e.not {
		ok = !ok
	}
	return boolValue(ok), nil
}

func boolValue(b bool) Value {
	if b {
		return Int(1)
	}
	return Int(0)
}

func truth(v Value) bool {
	switch v.Kind {
	case KindNull:
		return false
	case KindInt:
		return v.Int != 0
	case KindFloat:
		return v.Float != 0
	case KindText:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(v.Bytes)), 64)
		return err == nil && f != 0
	}
	return true
}

// compareValues implements SQLite's storage class order and BINARY comparison.
// The compiled raw-filter path applies affinity separately.
func compareValues(a, b Value) int {
	ra, rb := valueRank(a), valueRank(b)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch a.Kind {
	case KindInt:
		if b.Kind == KindInt {
			switch {
			case a.Int < b.Int:
				return -1
			case a.Int > b.Int:
				return 1
			}
			return 0
		}
		af, bf := float64(a.Int), b.Float
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		}
		return 0
	case KindFloat:
		if b.Kind == KindInt {
			bf := float64(b.Int)
			switch {
			case a.Float < bf:
				return -1
			case a.Float > bf:
				return 1
			}
			return 0
		}
		switch {
		case a.Float < b.Float:
			return -1
		case a.Float > b.Float:
			return 1
		}
		return 0
	case KindText, KindBlob:
		// bytes.Compare orders UTF-8 text the same way strings.Compare does,
		// without allocating a string per comparison.
		return bytes.Compare(a.Bytes, b.Bytes)
	}
	return 0
}

// topRows keeps the best rows of an ordered scan while it runs: a max-heap on
// the total order (the ORDER BY keys, then the input position) whose root is the
// worst row kept so far.
type topRows struct {
	rows  []topRow
	keep  int
	order []orderTerm
	colls []string
	cmps  []orderComp
	seq   int
	// scratch holds the keys of the row being tested, so a row that is not
	// kept costs no allocation.
	scratch []Value
}

type topRow struct {
	rowid int64
	vals  []Value
	keys  []Value
	seq   int
}

func (t *topRows) less(a, b *topRow) bool {
	if t.cmps == nil {
		t.cmps = newOrderComps(t.order, t.colls)
	}
	for k := range t.cmps {
		c := t.cmps[k].compare(a.keys[k], b.keys[k])
		if c != 0 {
			return c < 0
		}
	}
	return a.seq < b.seq
}

func (t *topRows) add(rowid int64, vals []Value, keep *valueArena) error {
	if cap(t.scratch) < len(t.order) {
		t.scratch = make([]Value, len(t.order))
	}
	keys := t.scratch[:len(t.order)]
	for k, o := range t.order {
		v, err := o.expr.eval(rowid, vals)
		if err != nil {
			return err
		}
		keys[k] = v
	}
	row := topRow{rowid: rowid, vals: vals, keys: keys, seq: t.seq}
	t.seq++
	if len(t.rows) < t.keep {
		// Only a kept row owns its keys, and its values are copied out of the
		// scanner's buffer; a discarded row costs neither.
		row.keys = append([]Value(nil), keys...)
		if keep != nil {
			row.vals = keep.copyOf(vals)
		}
		t.rows = append(t.rows, row)
		if len(t.rows) == t.keep {
			heap.Init(t)
		}
		return nil
	}
	if t.less(&row, &t.rows[0]) {
		if keep != nil {
			row.vals = keep.copyOf(vals)
		}
		t.rows[0].vals = row.vals
		t.rows[0].rowid = row.rowid
		t.rows[0].seq = row.seq
		copy(t.rows[0].keys, keys)
		heap.Fix(t, 0)
	}
	return nil
}

// byInputOrder returns the kept rows in scan order, which the caller's stable
// sort turns into the requested order with the same tie behaviour as a full
// sort would give.
func (t *topRows) byInputOrder() []outRow {
	sort.Slice(t.rows, func(i, j int) bool { return t.rows[i].seq < t.rows[j].seq })
	out := make([]outRow, len(t.rows))
	for i := range t.rows {
		out[i].rowid = t.rows[i].rowid
		out[i].vals = t.rows[i].vals
	}
	return out
}

func (t *topRows) Len() int           { return len(t.rows) }
func (t *topRows) Less(i, j int) bool { return t.less(&t.rows[j], &t.rows[i]) }
func (t *topRows) Swap(i, j int)      { t.rows[i], t.rows[j] = t.rows[j], t.rows[i] }
func (t *topRows) Push(x any)         { t.rows = append(t.rows, x.(topRow)) }
func (t *topRows) Pop() any {
	n := len(t.rows)
	row := t.rows[n-1]
	t.rows = t.rows[:n-1]
	return row
}

// rowOrderHeap keeps the rows that sort first in a max-heap, so the worst of the
// kept rows sits at the root.
type rowOrderHeap struct {
	idx  []int
	less func(a, b int) bool
}

func (h *rowOrderHeap) Len() int           { return len(h.idx) }
func (h *rowOrderHeap) Less(i, j int) bool { return h.less(h.idx[j], h.idx[i]) }
func (h *rowOrderHeap) Swap(i, j int)      { h.idx[i], h.idx[j] = h.idx[j], h.idx[i] }
func (h *rowOrderHeap) Push(x any)         { h.idx = append(h.idx, x.(int)) }
func (h *rowOrderHeap) Pop() any {
	n := len(h.idx)
	v := h.idx[n-1]
	h.idx = h.idx[:n-1]
	return v
}

// orderComp is one ORDER BY term prepared for a sort: the direction, where NULLs go and
// the collation's kind are decided once, so a comparison does not switch on operators or
// compare collation strings.
type orderComp struct {
	coll       string
	kind       orderCollKind
	desc       bool
	nullsFirst bool
}

type orderCollKind uint8

const (
	orderCollBinary orderCollKind = iota
	orderCollNoCase
	orderCollRTrim
	orderCollOther
)

func orderCollKindOf(coll string) orderCollKind {
	switch coll {
	case "", "BINARY":
		return orderCollBinary
	case "NOCASE":
		return orderCollNoCase
	case "RTRIM":
		return orderCollRTrim
	}
	return orderCollOther
}

// newOrderComps prepares the terms of one ORDER BY list.
func newOrderComps(order []orderTerm, colls []string) []orderComp {
	out := make([]orderComp, len(order))
	for k := range order {
		o := order[k]
		first := !o.desc
		if o.nullsSet {
			first = o.nullsFirst
		}
		coll := ""
		if k < len(colls) {
			coll = colls[k]
		}
		out[k] = orderComp{coll: coll, kind: orderCollKindOf(coll), desc: o.desc, nullsFirst: first}
	}
	return out
}

func (c *orderComp) compare(a, b Value) int {
	if a.Kind == KindNull || b.Kind == KindNull {
		if a.Kind == KindNull && b.Kind == KindNull {
			return 0
		}
		if a.Kind == KindNull {
			if c.nullsFirst {
				return -1
			}
			return 1
		}
		if c.nullsFirst {
			return 1
		}
		return -1
	}
	var r int
	switch {
	case a.Kind == KindInt && b.Kind == KindInt:
		// Numbers order the same under every collation, so the common case skips
		// valueRank and the generic switch.
		switch {
		case a.Int < b.Int:
			r = -1
		case a.Int > b.Int:
			r = 1
		}
	case a.Kind == KindInt && b.Kind == KindFloat:
		af, bf := float64(a.Int), b.Float
		switch {
		case af < bf:
			r = -1
		case af > bf:
			r = 1
		}
	case a.Kind == KindFloat && b.Kind == KindInt:
		af, bf := a.Float, float64(b.Int)
		switch {
		case af < bf:
			r = -1
		case af > bf:
			r = 1
		}
	case a.Kind == KindFloat && b.Kind == KindFloat:
		switch {
		case a.Float < b.Float:
			r = -1
		case a.Float > b.Float:
			r = 1
		}
	case a.Kind == KindText && b.Kind == KindText:
		switch c.kind {
		case orderCollBinary:
			r = bytes.Compare(a.Bytes, b.Bytes)
		case orderCollNoCase:
			r = compareFoldASCII(a.Bytes, b.Bytes)
		case orderCollRTrim:
			r = bytes.Compare(trimRightSpace(a.Bytes), trimRightSpace(b.Bytes))
		default:
			r = compareIndexValue(a, b, c.coll)
		}
	default:
		r = compareCollated(a, b, c.coll)
	}
	if c.desc {
		r = -r
	}
	return r
}

// compareOrderTermColl is compareOrderTerm with the collation resolved already.
func compareOrderTermColl(o orderTerm, coll string, a, b Value) int {
	if a.Kind == KindNull || b.Kind == KindNull {
		if a.Kind == KindNull && b.Kind == KindNull {
			return 0
		}
		first := !o.desc
		if o.nullsSet {
			first = o.nullsFirst
		}
		if a.Kind == KindNull {
			if first {
				return -1
			}
			return 1
		}
		if first {
			return 1
		}
		return -1
	}
	c := compareCollated(a, b, coll)
	if o.desc {
		c = -c
	}
	return c
}

func compareOrderTerm(o orderTerm, a, b Value) int {
	if a.Kind == KindNull || b.Kind == KindNull {
		if a.Kind == KindNull && b.Kind == KindNull {
			return 0
		}
		first := !o.desc
		if o.nullsSet {
			first = o.nullsFirst
		}
		if a.Kind == KindNull {
			if first {
				return -1
			}
			return 1
		}
		if first {
			return 1
		}
		return -1
	}
	c := compareCollated(a, b, exprCollation(o.expr))
	if o.desc {
		c = -c
	}
	return c
}

func valueRank(v Value) int {
	switch v.Kind {
	case KindNull:
		return 0
	case KindInt, KindFloat:
		return 1
	case KindText:
		return 2
	case KindBlob:
		return 3
	}
	return 0
}

type sqlTok struct {
	kind int // 0 ident, 1 number, 2 string, 3 op, 4 punct, 5 star
	text string
	val  Value
}

const (
	tokIdent = iota
	tokNumber
	tokString
	tokOp
	tokPunct
	tokStar
	tokParam
)

func lexSQL(s string) ([]sqlTok, error) {
	var out []sqlTok
	nextParam := 0
	paramNames := map[string]int{}
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '-' && i+1 < len(s) && s[i+1] == '-' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			}
			continue
		}
		if (c == 'x' || c == 'X') && i+1 < len(s) && s[i+1] == '\'' {
			v, n, err := parseBlobLiteral(s[i+1:])
			if err != nil {
				return nil, err
			}
			out = append(out, sqlTok{kind: tokString, text: s[i : i+1+n], val: v})
			i += 1 + n
			continue
		}
		if c == '\'' {
			v, n, err := parseLiteral(s[i:])
			if err != nil {
				return nil, err
			}
			out = append(out, sqlTok{kind: tokString, text: s[i : i+n], val: v})
			i += n
			continue
		}
		if c == '"' || c == '`' || c == '[' {
			name, n, err := scanName(s, i)
			if err != nil {
				return nil, err
			}
			out = append(out, sqlTok{kind: tokIdent, text: name})
			i = n
			continue
		}
		if c == '?' {
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			n := 0
			if j > i+1 {
				n, _ = strconv.Atoi(s[i+1 : j])
			} else {
				n = nextParam + 1
			}
			nextParam = n
			out = append(out, sqlTok{kind: tokParam, text: s[i:j], val: Int(int64(n))})
			i = j
			continue
		}
		if c == ':' || c == '@' || c == '$' {
			j := i + 1
			for j < len(s) && isParamNameByte(s[j]) {
				j++
			}
			if j > i+1 {
				name := s[i+1 : j]
				n, ok := paramNames[name]
				if !ok {
					nextParam++
					n = nextParam
					paramNames[name] = n
				}
				out = append(out, sqlTok{kind: tokParam, text: s[i:j], val: Int(int64(n))})
				i = j
				continue
			}
		}
		if c == '*' {
			out = append(out, sqlTok{kind: tokStar, text: "*"})
			i++
			continue
		}
		if c == '-' && i+1 < len(s) && s[i+1] == '>' {
			op := "->"
			i += 2
			if i < len(s) && s[i] == '>' {
				op = "->>"
				i++
			}
			out = append(out, sqlTok{kind: tokOp, text: op})
			continue
		}
		if c == '|' && i+1 < len(s) && s[i+1] == '|' {
			out = append(out, sqlTok{kind: tokOp, text: "||"})
			i += 2
			continue
		}
		if c == '&' || c == '|' || c == '~' {
			out = append(out, sqlTok{kind: tokOp, text: string(c)})
			i++
			continue
		}
		if c == '+' || c == '-' || c == '/' || c == '%' {
			out = append(out, sqlTok{kind: tokOp, text: string(c)})
			i++
			continue
		}
		if c == '(' || c == ')' || c == ',' || c == ';' {
			out = append(out, sqlTok{kind: tokPunct, text: string(c)})
			i++
			continue
		}
		if c == '.' {
			out = append(out, sqlTok{kind: tokPunct, text: "."})
			i++
			continue
		}
		if c == '?' {
			return nil, fmt.Errorf("%w: unbound parameter", ErrSyntax)
		}
		if strings.ContainsRune("=<>!", rune(c)) {
			j := i + 1
			if j < len(s) && strings.ContainsRune("=<>", rune(s[j])) {
				j++
			}
			out = append(out, sqlTok{kind: tokOp, text: s[i:j]})
			i = j
			continue
		}
		if c == '0' && i+1 < len(s) && (s[i+1] == 'x' || s[i+1] == 'X') {
			// A hexadecimal integer literal, which the C library has accepted since 3.46:
			// 0x1F600 is 128512, and a value beyond the signed 64-bit range becomes a real.
			j := i + 2
			for j < len(s) && isHexDigitByte(s[j]) {
				j++
			}
			if j > i+2 {
				v, err := parseHexLiteral(s[i:j])
				if err != nil {
					return nil, err
				}
				out = append(out, sqlTok{kind: tokNumber, text: s[i:j], val: v})
				i = j
				continue
			}
		}
		if c >= '0' && c <= '9' || c == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
			j := i
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.' || s[j] == 'e' || s[j] == 'E' || s[j] == '+' && j > i && (s[j-1] == 'e' || s[j-1] == 'E') || s[j] == '-' && j > i && (s[j-1] == 'e' || s[j-1] == 'E')) {
				j++
			}
			v, _, err := parseLiteral(s[i:j])
			if err != nil {
				return nil, err
			}
			out = append(out, sqlTok{kind: tokNumber, text: s[i:j], val: v})
			i = j
			continue
		}
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			j := i
			for j < len(s) && (s[j] == '_' || s[j] == '$' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 0x80) {
				j++
			}
			out = append(out, sqlTok{kind: tokIdent, text: s[i:j]})
			i = j
			continue
		}
		return nil, fmt.Errorf("%w: character %q", ErrSyntax, c)
	}
	return out, nil
}

// isHexDigitByte reports whether c is a hexadecimal digit.
func isHexDigitByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// parseHexLiteral converts a 0x... literal the way the C library reads one: up to 64 bits,
// the value is an unsigned 64-bit integer reinterpreted as signed, so 0xFFFFFFFFFFFFFFFF is
// -1 and 0x8000000000000000 is the smallest integer; a longer literal is an error.
func parseHexLiteral(s string) (Value, error) {
	u, err := strconv.ParseUint(s[2:], 16, 64)
	if err != nil {
		return Value{}, fmt.Errorf("hex literal too big: %s", s)
	}
	return Int(int64(u)), nil
}

func hexDigitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	default:
		return int(c-'A') + 10
	}
}

func parseBlobLiteral(s string) (Value, int, error) {
	if len(s) == 0 || s[0] != '\'' {
		return Value{}, 0, fmt.Errorf("%w: blob literal", ErrSyntax)
	}
	end := 1
	for end < len(s) && s[end] != '\'' {
		end++
	}
	if end >= len(s) {
		return Value{}, 0, fmt.Errorf("%w: unterminated blob literal", ErrSyntax)
	}
	raw := s[1:end]
	if len(raw)%2 != 0 {
		return Value{}, 0, fmt.Errorf("%w: blob literal needs an even number of hex digits", ErrSyntax)
	}
	b, err := hex.DecodeString(raw)
	if err != nil {
		return Value{}, 0, fmt.Errorf("%w: blob literal", ErrSyntax)
	}
	return Blob(b), end + 1, nil
}

func findSelectFrom(s string, start int) int {
	for {
		pos := findTopLevelKeyword(s[start:], "FROM")
		if pos < 0 {
			return -1
		}
		abs := start + pos
		before := strings.TrimSpace(s[start:abs])
		if hasSuffixWord(before, "DISTINCT") {
			b := strings.TrimSpace(before[:len(before)-len("DISTINCT")])
			if hasSuffixWord(b, "IS") || hasSuffixWord(b, "NOT") &&
				hasSuffixWord(strings.TrimSpace(b[:len(b)-len("NOT")]), "IS") {
				start = abs + len("FROM")
				continue
			}
		}
		return abs
	}
}

func parseSelect(sql string) (*selectQuery, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "SELECT") {
		return nil, fmt.Errorf("%w: expected SELECT", ErrSyntax)
	}
	i := skipSpace(s, 6)
	var err error
	q := &selectQuery{limit: -1}
	if hasWordAt(s, i, "DISTINCT") {
		q.distinct = true
		i = skipSpace(s, i+8)
	} else if hasWordAt(s, i, "ALL") {
		i = skipSpace(s, i+3)
	}
	from := findSelectFrom(s, i)
	var list string
	var tail string
	if from >= 0 {
		list = strings.TrimSpace(s[i:from])
		i = skipSpace(s, from+4)
		items, next, err := parseFrom(s, i)
		if err != nil {
			return nil, err
		}
		q.from = items
		q.table = items[0].table
		tail = s[next:]
	} else {
		cutoff := len(s)
		for _, name := range []string{"WHERE", "GROUP", "HAVING", "ORDER", "LIMIT"} {
			if pos := findTopLevelKeyword(s[i:], name); pos >= 0 {
				if i+pos < cutoff {
					cutoff = i + pos
				}
			}
		}
		list = strings.TrimSpace(s[i:cutoff])
		tail = s[cutoff:]
	}
	if list == "" {
		return nil, fmt.Errorf("%w: empty select list", ErrSyntax)
	}
	for _, part := range splitTopLevel(list) {
		it, err := parseSelectItem(part)
		if err != nil {
			return nil, err
		}
		q.items = append(q.items, it)
	}
	type clause struct {
		name string
		pos  int
	}
	var clauses []clause
	for _, name := range []string{"WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT"} {
		if pos := findTopLevelKeyword(tail, name); pos >= 0 {
			clauses = append(clauses, clause{name: name, pos: pos})
		}
	}
	sort.Slice(clauses, func(a, b int) bool { return clauses[a].pos < clauses[b].pos })
	for n, cl := range clauses {
		end := len(tail)
		if n+1 < len(clauses) {
			end = clauses[n+1].pos
		}
		body := strings.TrimSpace(tail[cl.pos+len(cl.name) : end])
		switch cl.name {
		case "WHERE":
			q.where, err = parseExprText(body)
			if err != nil {
				return nil, err
			}
		case "GROUP":
			body = strings.TrimSpace(stripLeadingWord(body, "BY"))
			if body == "" {
				return nil, fmt.Errorf("%w: GROUP BY needs an expression", ErrSyntax)
			}
			for _, part := range splitTopLevel(body) {
				e, err := parseExprText(part)
				if err != nil {
					return nil, err
				}
				q.group = append(q.group, e)
			}
		case "HAVING":
			q.having, err = parseExprText(body)
			if err != nil {
				return nil, err
			}
		case "ORDER":
			body = strings.TrimSpace(stripLeadingWord(body, "BY"))
			if body == "" {
				return nil, fmt.Errorf("%w: ORDER BY needs an expression", ErrSyntax)
			}
			for _, part := range splitTopLevel(body) {
				term := strings.TrimSpace(part)
				desc := false
				nullsSet, nullsFirst := false, false
				if hasSuffixWord(term, "LAST") {
					before := strings.TrimSpace(term[:len(term)-4])
					if !hasSuffixWord(before, "NULLS") {
						return nil, fmt.Errorf("%w: NULLS LAST", ErrSyntax)
					}
					term = strings.TrimSpace(before[:len(before)-5])
					nullsSet = true
				} else if hasSuffixWord(term, "FIRST") {
					before := strings.TrimSpace(term[:len(term)-5])
					if !hasSuffixWord(before, "NULLS") {
						return nil, fmt.Errorf("%w: NULLS FIRST", ErrSyntax)
					}
					term = strings.TrimSpace(before[:len(before)-5])
					nullsSet, nullsFirst = true, true
				}
				if hasSuffixWord(term, "DESC") {
					desc = true
					term = strings.TrimSpace(term[:len(term)-4])
				} else if hasSuffixWord(term, "ASC") {
					term = strings.TrimSpace(term[:len(term)-3])
				}
				e, err := parseExprText(term)
				if err != nil {
					return nil, err
				}
				if nullsSet {
					// SQLite default: ASC puts NULLs first, DESC puts them last.
					_ = nullsFirst
				}
				q.order = append(q.order, orderTerm{expr: e, desc: desc, nullsSet: nullsSet, nullsFirst: nullsFirst})
			}
		case "WINDOW":
			if body == "" {
				return nil, fmt.Errorf("%w: WINDOW needs definitions", ErrSyntax)
			}
			if q.windows == nil {
				q.windows = make(map[string]windowSpec)
			}
			for _, part := range splitTopLevel(body) {
				part = strings.TrimSpace(part)
				name, next, err := scanName(part, 0)
				if err != nil {
					return nil, err
				}
				next = skipSpace(part, next)
				if !hasWordAt(part, next, "AS") {
					return nil, fmt.Errorf("%w: expected AS in WINDOW", ErrSyntax)
				}
				next = skipSpace(part, next+2)
				toks, err := lexSQL(part[next:])
				if err != nil {
					return nil, err
				}
				wp := &tokParser{toks: toks}
				we, err := wp.over(&windowExpr{})
				if err != nil {
					return nil, err
				}
				q.windows[strings.ToLower(name)] = we.(*windowExpr).spec
			}
		case "LIMIT":
			q.limit, q.offset, err = parseLimit(body)
			if err != nil {
				return nil, err
			}
		}
	}
	for i := range q.order {
		lit, ok := q.order[i].expr.(*qlit)
		if !ok || lit.v.Kind != KindInt {
			continue
		}
		n := int(lit.v.Int)
		// A star item has no expression until the stars are expanded, which needs
		// the tables, so an ordinal that could name one is resolved in resolveJoin.
		// That also covers an ordinal past a star's single item, which may still be
		// in range once the star expands.
		if n >= 1 && n <= len(q.items) && q.items[n-1].expr != nil {
			q.order[i].expr = q.items[n-1].expr
			continue
		}
		if selectHasStar(q.items) {
			continue
		}
		return nil, fmt.Errorf("%w: ORDER BY term out of range", ErrSyntax)
	}
	for i := range q.order {
		if c, ok := q.order[i].expr.(*qcol); ok && c.table == "" {
			for _, it := range q.items {
				if it.label != "" && strings.EqualFold(it.label, c.name) {
					q.order[i].expr = it.expr
					break
				}
			}
		}
	}
	for i := range q.group {
		if lit, ok := q.group[i].(*qlit); ok && lit.v.Kind == KindInt {
			n := int(lit.v.Int)
			if selectHasStar(q.items) && (n < 1 || n > len(q.items) || q.items[n-1].expr == nil) {
				// Resolved against the expanded columns in resolveJoin.
				continue
			}
			if n < 1 || n > len(q.items) {
				return nil, fmt.Errorf("%w: GROUP BY term out of range", ErrSyntax)
			}
			q.group[i] = q.items[n-1].expr
			continue
		}
		if c, ok := q.group[i].(*qcol); ok && c.table == "" {
			for _, it := range q.items {
				if it.label != "" && strings.EqualFold(it.label, c.name) {
					q.group[i] = it.expr
					break
				}
			}
		}
	}
	for _, it := range q.items {
		we, ok := it.expr.(*windowExpr)
		if !ok || we.specName == "" {
			continue
		}
		spec, ok := q.windows[strings.ToLower(we.specName)]
		if !ok {
			return nil, fmt.Errorf("%w: no such window: %s", ErrNoTable, we.specName)
		}
		if we.spec.partition != nil && len(we.spec.partition) > 0 {
			return nil, fmt.Errorf("%w: cannot override PARTITION BY of named window", ErrSyntax)
		}
		if len(we.spec.order) == 0 {
			we.spec.order = spec.order
		}
		if we.spec.frame == nil {
			we.spec.frame = spec.frame
		}
		if len(we.spec.partition) == 0 {
			we.spec.partition = spec.partition
		}
	}
	if len(q.items) == 1 && !q.distinct && len(q.group) == 0 && q.having == nil {
		if a, ok := q.items[0].expr.(*aggExpr); ok && a.name == "count" && a.star {
			q.count = true
		}
	}
	renumberSelect(q)
	return q, nil
}

func parseFrom(s string, i int) ([]fromItem, int, error) {
	item, next, err := parseFromTable(s, i)
	if err != nil {
		return nil, i, err
	}
	items := []fromItem{item}
	i = next
	for {
		i = skipSpace(s, i)
		if i >= len(s) {
			return items, i, nil
		}
		if s[i] == ',' {
			it, next, err := parseFromTable(s, skipSpace(s, i+1))
			if err != nil {
				return nil, i, err
			}
			items = append(items, it)
			i = next
			continue
		}
		left := false
		right := false
		full := false
		natural := false
		cross := false
		joined := false
		if hasWordAt(s, i, "NATURAL") {
			natural = true
			i = skipSpace(s, i+7)
		}
		if hasWordAt(s, i, "RIGHT") {
			right = true
			i = skipSpace(s, i+5)
			if hasWordAt(s, i, "OUTER") {
				i = skipSpace(s, i+5)
			}
			if !hasWordAt(s, i, "JOIN") {
				return nil, i, fmt.Errorf("%w: expected JOIN", ErrSyntax)
			}
			i = skipSpace(s, i+4)
			joined = true
		} else if hasWordAt(s, i, "FULL") {
			full = true
			i = skipSpace(s, i+4)
			if hasWordAt(s, i, "OUTER") {
				i = skipSpace(s, i+5)
			}
			if !hasWordAt(s, i, "JOIN") {
				return nil, i, fmt.Errorf("%w: expected JOIN", ErrSyntax)
			}
			i = skipSpace(s, i+4)
			joined = true
		} else if hasWordAt(s, i, "LEFT") {
			left = true
			i = skipSpace(s, i+4)
			if hasWordAt(s, i, "OUTER") {
				i = skipSpace(s, i+5)
			}
			if !hasWordAt(s, i, "JOIN") {
				return nil, i, fmt.Errorf("%w: expected JOIN", ErrSyntax)
			}
			i = skipSpace(s, i+4)
			joined = true
		} else if hasWordAt(s, i, "INNER") {
			i = skipSpace(s, i+5)
			if !hasWordAt(s, i, "JOIN") {
				return nil, i, fmt.Errorf("%w: expected JOIN", ErrSyntax)
			}
			i = skipSpace(s, i+4)
			joined = true
		} else if hasWordAt(s, i, "CROSS") {
			cross = true
			i = skipSpace(s, i+5)
			if !hasWordAt(s, i, "JOIN") {
				return nil, i, fmt.Errorf("%w: expected JOIN", ErrSyntax)
			}
			i = skipSpace(s, i+4)
			joined = true
		} else if hasWordAt(s, i, "JOIN") {
			i = skipSpace(s, i+4)
			joined = true
		}
		if !joined {
			if natural {
				return nil, i, fmt.Errorf("%w: NATURAL needs a JOIN", ErrSyntax)
			}
			return items, i, nil
		}
		if natural && cross {
			return nil, i, fmt.Errorf("%w: NATURAL CROSS JOIN", ErrSyntax)
		}
		it, next, err := parseFromTable(s, i)
		if err != nil {
			return nil, i, err
		}
		it.left = left
		it.right = right
		it.full = full
		it.natural = natural
		i = skipSpace(s, next)
		if natural {
			if hasWordAt(s, i, "ON") || hasWordAt(s, i, "USING") {
				return nil, i, fmt.Errorf("%w: NATURAL JOIN cannot have ON or USING", ErrSyntax)
			}
		} else if hasWordAt(s, i, "ON") {
			start := skipSpace(s, i+2)
			stop := findTopLevelKeyword(s[start:], "JOIN LEFT RIGHT FULL INNER CROSS NATURAL OUTER WHERE GROUP HAVING ORDER LIMIT")
			if stop < 0 {
				stop = len(s) - start
			}
			text := strings.TrimSpace(s[start : start+stop])
			e, err := parseExprText(text)
			if err != nil {
				return nil, i, err
			}
			it.on = e
			i = start + stop
		} else if hasWordAt(s, i, "USING") {
			i = skipSpace(s, i+5)
			if i >= len(s) || s[i] != '(' {
				return nil, i, fmt.Errorf("%w: expected ( after USING", ErrSyntax)
			}
			i++
			for {
				name, next, err := scanName(s, skipSpace(s, i))
				if err != nil {
					return nil, i, err
				}
				it.using = append(it.using, name)
				i = skipSpace(s, next)
				if i < len(s) && s[i] == ')' {
					i++
					break
				}
				if i >= len(s) || s[i] != ',' {
					return nil, i, fmt.Errorf("%w: expected , or ) in USING", ErrSyntax)
				}
				i++
			}
		} else if left && !natural {
			return nil, i, fmt.Errorf("%w: LEFT JOIN needs ON", ErrSyntax)
		}
		items = append(items, it)
	}
}

func parseFromTable(s string, i int) (fromItem, int, error) {
	i = skipSpace(s, i)
	if i < len(s) && s[i] == '(' {
		end, ok := matchingParen(s, i)
		if !ok {
			return fromItem{}, i, fmt.Errorf("%w: unterminated derived table", ErrSyntax)
		}
		inner := strings.TrimSpace(s[i+1 : end])
		// A derived table holds a SELECT (simple or compound), a VALUES list, or a
		// WITH clause whose body is one of those. The derived table is executed as
		// its own statement, so all three take the same path.
		if !startsWithSelect(inner) && !hasWordAt(inner, 0, "VALUES") && !hasWordAt(inner, 0, "WITH") {
			return fromItem{}, i, fmt.Errorf("%w: derived table must be a SELECT, VALUES or WITH", ErrUnsupported)
		}
		it := fromItem{subquery: inner}
		i, err := parseFromAlias(s, end+1, &it)
		if err != nil {
			return fromItem{}, i, err
		}
		return it, i, nil
	}
	name, next, err := scanName(s, i)
	if err != nil {
		return fromItem{}, i, err
	}
	it := fromItem{table: name}
	i = skipSpace(s, next)
	if i < len(s) && s[i] == '(' {
		end, ok := matchingParen(s, i)
		if !ok {
			return fromItem{}, i, fmt.Errorf("%w: unterminated table function", ErrSyntax)
		}
		it.funcName = name
		inner := strings.TrimSpace(s[i+1 : end])
		if inner != "" {
			for _, part := range splitTopLevel(inner) {
				e, err := parseExprText(part)
				if err != nil {
					return fromItem{}, i, err
				}
				it.funcArgs = append(it.funcArgs, e)
			}
		}
		i = skipSpace(s, end+1)
	}
	if i < len(s) && s[i] == '.' {
		second, next, err := scanName(s, skipSpace(s, i+1))
		if err != nil {
			return fromItem{}, i, err
		}
		it.schema = name
		it.table = second
		i = skipSpace(s, next)
	}
	i, err = parseFromAlias(s, i, &it)
	if err != nil {
		return fromItem{}, i, err
	}
	return it, i, nil
}

func parseFromAlias(s string, i int, it *fromItem) (int, error) {
	i = skipSpace(s, i)
	if hasWordAt(s, i, "AS") {
		alias, next, err := scanName(s, skipSpace(s, i+2))
		if err != nil {
			return i, err
		}
		it.alias = alias
		return next, nil
	}
	i = skipSpace(s, i)
	if hasWordAt(s, i, "INDEXED") {
		j := skipSpace(s, i+len("INDEXED"))
		if hasWordAt(s, j, "BY") {
			name, next, err := scanName(s, skipSpace(s, j+2))
			if err != nil {
				return i, err
			}
			it.indexedBy = name
			return next, nil
		}
	}
	if hasWordAt(s, i, "NOT") {
		j := skipSpace(s, i+len("NOT"))
		if hasWordAt(s, j, "INDEXED") {
			it.notIndexed = true
			return skipSpace(s, j+len("INDEXED")), nil
		}
	}
	if i >= len(s) || s[i] == ',' || s[i] == ')' {
		return i, nil
	}
	alias, next, err := scanName(s, i)
	if err != nil {
		return i, nil
	}
	if fromAliasKeyword(alias) {
		return i, nil
	}
	it.alias = alias
	return next, nil
}

func fromAliasKeyword(s string) bool {
	switch strings.ToUpper(s) {
	case "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET", "JOIN", "LEFT", "RIGHT", "FULL", "INNER", "CROSS", "NATURAL", "ON", "USING", "UNION", "INTERSECT", "EXCEPT", "WINDOW", "RETURNING", "SET", "VALUES", "INDEXED", "NOT":
		return true
	}
	return false
}

func parseSelectItem(text string) (selectItem, error) {
	text = strings.TrimSpace(text)
	if text == "*" {
		return selectItem{name: "*"}, nil
	}
	exprText := text
	label := ""
	if as := findTopLevelKeyword(text, "AS"); as >= 0 {
		exprText = strings.TrimSpace(text[:as])
		label = unquoteName(strings.TrimSpace(text[as+2:]))
	}
	toks, err := lexSQL(exprText)
	if err != nil {
		return selectItem{}, err
	}
	tp := &tokParser{toks: toks}
	e, err := tp.orExpr()
	if err != nil {
		return selectItem{}, err
	}
	if tp.pos < len(toks) {
		rem := toks[tp.pos:]
		if label == "" && len(rem) == 1 && (rem[0].kind == tokIdent || rem[0].kind == tokString) {
			label = unquoteName(rem[0].text)
			tp.pos++
		}
	}
	if tp.pos != len(toks) {
		return selectItem{}, fmt.Errorf("%w: trailing tokens in expression", ErrSyntax)
	}
	name := exprText
	if c, ok := e.(*qcol); ok {
		name = c.name
	}
	return selectItem{name: name, label: label, expr: e}, nil
}

// isAllDigits reports a numeric literal made only of digits.
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseExprText(s string) (qexpr, error) {
	toks, err := lexSQL(s)
	if err != nil {
		return nil, err
	}
	p := &tokParser{toks: toks}
	e, err := p.orExpr()
	if err != nil {
		return nil, err
	}
	if p.pos != len(p.toks) {
		return nil, fmt.Errorf("%w: trailing tokens in expression", ErrSyntax)
	}
	return e, nil
}

func stripLeadingWord(s, word string) string {
	if hasWordAt(s, 0, word) {
		return strings.TrimSpace(s[len(word):])
	}
	return s
}

func hasSuffixWord(s, word string) bool {
	if len(s) < len(word) {
		return false
	}
	if !strings.EqualFold(s[len(s)-len(word):], word) {
		return false
	}
	if len(s) == len(word) {
		return true
	}
	c := s[len(s)-len(word)-1]
	return !(c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80)
}

func parseLimit(body string) (int, int, error) {
	body = strings.TrimSpace(body)
	offIdx := findTopLevelKeyword(body, "OFFSET")
	limitText := body
	offset := 0
	if offIdx >= 0 {
		limitText = strings.TrimSpace(body[:offIdx])
		offText := strings.TrimSpace(body[offIdx+6:])
		n, err := strconv.Atoi(offText)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: OFFSET", ErrSyntax)
		}
		offset = n
	}
	limit, err := strconv.Atoi(limitText)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: LIMIT", ErrSyntax)
	}
	return limit, offset, nil
}

func (q *selectQuery) hasWindow() bool {
	for _, it := range q.items {
		if _, ok := it.expr.(*windowExpr); ok {
			return true
		}
	}
	return false
}

func (q *selectQuery) hasAggregate() bool {
	for _, it := range q.items {
		if exprHasAggregate(it.expr) {
			return true
		}
	}
	if exprHasAggregate(q.having) {
		return true
	}
	for _, o := range q.order {
		if exprHasAggregate(o.expr) {
			return true
		}
	}
	return false
}

func applyQueryLikeCase(q *selectQuery, caseSensitive bool) {
	for i := range q.items {
		applyExprLikeCase(q.items[i].expr, caseSensitive)
	}
	applyExprLikeCase(q.where, caseSensitive)
	for _, e := range q.group {
		applyExprLikeCase(e, caseSensitive)
	}
	applyExprLikeCase(q.having, caseSensitive)
	for i := range q.order {
		applyExprLikeCase(q.order[i].expr, caseSensitive)
	}
	for i := range q.from {
		applyExprLikeCase(q.from[i].on, caseSensitive)
	}
}

func applyExprLikeCase(e qexpr, caseSensitive bool) {
	walkExpr(e, func(n qexpr) {
		if x, ok := n.(*qlike); ok {
			x.caseSensitive = caseSensitive
		}
	})
}

func applyQueryDB(q *selectQuery, db *DB) {
	q.reverse = db.pragmaIntValue("reverse_unordered_selects") != 0
	for i := range q.items {
		applyExprDB(q.items[i].expr, db)
	}
	applyExprDB(q.where, db)
	for _, e := range q.group {
		applyExprDB(e, db)
	}
	applyExprDB(q.having, db)
	for i := range q.order {
		applyExprDB(q.order[i].expr, db)
	}
	for i := range q.from {
		applyExprDB(q.from[i].on, db)
	}
}

func applyExprDB(e qexpr, db *DB) {
	walkExpr(e, func(n qexpr) {
		switch x := n.(type) {
		case *funcExpr:
			x.db = db
		case *aggExpr:
			x.db = db
		case *windowExpr:
			x.db = db
		}
	})
}

func exprHasAggregate(e qexpr) bool {
	// A window function is not an aggregate for this question: the callers decide
	// separately whether the query has a window. Aggregates nested inside a window
	// argument are found because the walk descends into it.
	found := false
	walkExpr(e, func(n qexpr) {
		if _, ok := n.(*aggExpr); ok {
			found = true
		}
	})
	return found
}

func plainJoinVals(jt *joinTable, vals []Value) []Value {
	if jt.rowidExtra > 0 && jt.rowidExtra < len(vals) {
		return vals[:jt.rowidExtra]
	}
	return vals
}

type joinTable struct {
	tab            *Table
	rows           [][]Value
	names          []string
	extra          []string
	alias          string
	offset         int
	hidden         []bool
	rowidExtra     int
	fts            bool
	ftsTok         *ftsTokenizer
	ftsHides       bool
	ftsContentless bool
	// ftsTokens holds the per column token lists of each document when the
	// relation has no text of its own (a contentless table another engine
	// wrote). MATCH then evaluates against these instead of reading values.
	ftsTokens map[int64][][]string
}

// selectHasStar reports whether the select list still holds a star item, which
// has no expression until it is expanded against the tables.
func selectHasStar(items []selectItem) bool {
	for _, it := range items {
		if it.expr == nil {
			return true
		}
	}
	return false
}

// resolve maps names to column positions and expands SELECT *.
func (q *selectQuery) resolve(tab *Table) error {
	return q.resolveJoin([]joinTable{{tab: tab, offset: 0}})
}

func (q *selectQuery) resolveJoin(ts []joinTable) error {
	var items []selectItem
	for _, it := range q.items {
		if it.name == "*" {
			for _, jt := range ts {
				if jt.tab != nil {
					for i, c := range jt.tab.Columns {
						if joinHidden(&jt, i) {
							continue
						}
						items = append(items, selectItem{name: c.Name, expr: &qcol{name: c.Name, table: jt.alias, idx: jt.offset + i}})
					}
				} else {
					for i, name := range jt.names {
						if joinHidden(&jt, i) {
							continue
						}
						items = append(items, selectItem{name: name, expr: &qcol{name: name, table: jt.alias, idx: jt.offset + i}})
					}
				}
			}
			continue
		}
		if err := resolveExprJoin(it.expr, ts); err != nil {
			return err
		}
		items = append(items, it)
	}
	q.items = items
	// A GROUP BY ordinal that named a star is resolved now, against the columns
	// the star expanded to.
	for i := range q.group {
		if lit, ok := q.group[i].(*qlit); ok && lit.v.Kind == KindInt {
			n := int(lit.v.Int)
			if n < 1 || n > len(items) {
				return fmt.Errorf("%w: GROUP BY term out of range", ErrSyntax)
			}
			q.group[i] = items[n-1].expr
		}
	}
	// An ORDER BY ordinal that named a star is resolved now, against the columns
	// the star expanded to.
	for i := range q.order {
		lit, ok := q.order[i].expr.(*qlit)
		if !ok || lit.v.Kind != KindInt {
			continue
		}
		n := int(lit.v.Int)
		if n < 1 || n > len(items) {
			return fmt.Errorf("%w: ORDER BY term out of range", ErrSyntax)
		}
		q.order[i].expr = items[n-1].expr
	}
	if q.where != nil {
		if err := resolveExprJoin(q.where, ts); err != nil {
			return err
		}
	}
	for _, e := range q.group {
		if err := resolveExprJoin(e, ts); err != nil {
			return err
		}
	}
	if q.having != nil {
		if err := resolveExprJoin(q.having, ts); err != nil {
			return err
		}
	}
	for i := range q.order {
		if err := resolveExprJoin(q.order[i].expr, ts); err != nil {
			return err
		}
	}
	for i := range q.from {
		if q.from[i].on != nil {
			if err := resolveExprJoin(q.from[i].on, ts); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveExprJoin(e qexpr, ts []joinTable) error {
	switch x := e.(type) {
	case *qrow:
		for _, it := range x.items {
			if err := resolveExprJoin(it, ts); err != nil {
				return err
			}
		}
		return nil
	case *windowExpr:
		for _, a := range x.args {
			if err := resolveExprJoin(a, ts); err != nil {
				return err
			}
		}
		if x.filter != nil {
			if err := resolveExprJoin(x.filter, ts); err != nil {
				return err
			}
		}
		for _, p := range x.spec.partition {
			if err := resolveExprJoin(p, ts); err != nil {
				return err
			}
		}
		for i := range x.spec.order {
			if err := resolveExprJoin(x.spec.order[i].expr, ts); err != nil {
				return err
			}
		}
		return nil
	case *qlike:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		if err := resolveExprJoin(x.pattern, ts); err != nil {
			return err
		}
		if x.escape != nil {
			return resolveExprJoin(x.escape, ts)
		}
		return nil
	case *qbetween:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		if err := resolveExprJoin(x.lo, ts); err != nil {
			return err
		}
		if err := resolveExprJoin(x.hi, ts); err != nil {
			return err
		}
		x.leftAff = exprAffinity(x.left, ts)
		x.loAff = exprAffinity(x.lo, ts)
		x.hiAff = exprAffinity(x.hi, ts)
		x.cmpLo = comparisonAffinity(x.leftAff, x.loAff)
		x.cmpHi = comparisonAffinity(x.leftAff, x.hiAff)
		return nil
	case *qcast:
		return resolveExprJoin(x.e, ts)
	case *qcollate:
		return resolveExprJoin(x.e, ts)
	case *qcase:
		if x.base != nil {
			if err := resolveExprJoin(x.base, ts); err != nil {
				return err
			}
		}
		for i := range x.whens {
			if err := resolveExprJoin(x.whens[i].when, ts); err != nil {
				return err
			}
			if err := resolveExprJoin(x.whens[i].then, ts); err != nil {
				return err
			}
		}
		if x.els != nil {
			return resolveExprJoin(x.els, ts)
		}
		return nil
	case *qmatches:
		if err := resolveExprJoin(x.pattern, ts); err != nil {
			return err
		}
		c, ok := x.left.(*qcol)
		if !ok {
			return fmt.Errorf("%w: MATCH requires a full text table", ErrSyntax)
		}
		name := c.table
		if name == "" {
			name = c.name
		}
		jt := findJoinTable(ts, name)
		if jt == nil {
			return fmt.Errorf("%w: %s", ErrNoTable, name)
		}
		if !jt.fts {
			return fmt.Errorf("%w: MATCH on non-full-text table", ErrSyntax)
		}
		x.relOffset = jt.offset
		x.relWidth = len(jt.names)
		x.valid = true
		x.tok = jt.ftsTok
		x.hidesText = jt.ftsHides
		x.cols = jt.names
		x.tokens = jt.ftsTokens
		c.idx = -3
		return nil
	case *qcol:
		if x.idx != -2 {
			return nil
		}
		if strings.EqualFold(x.name, "rank") {
			if x.table != "" {
				jt := findJoinTable(ts, x.table)
				if jt != nil && jt.fts && joinColumnIndexAll(jt, x.name) < 0 {
					x.idx = -5
					x.rankTable = x.table
					return nil
				}
			} else {
				ftsCount := 0
				rankCol := false
				for _, jt := range ts {
					if joinColumnIndex(&jt, x.name) >= 0 {
						rankCol = true
					}
					if jt.fts {
						ftsCount++
					}
				}
				if !rankCol && ftsCount == 1 {
					for _, jt := range ts {
						if jt.fts {
							x.idx = -5
							x.rankTable = jt.alias
						}
					}
					return nil
				}
			}
		}
		if x.table != "" {
			jt := findJoinTable(ts, x.table)
			if jt == nil {
				return fmt.Errorf("%w: no such table: %s", ErrNoTable, x.table)
			}
			if isRowidName(x.name) {
				if len(ts) != 1 {
					return fmt.Errorf("%w: rowid with a join or derived table", ErrUnsupported)
				}
				if jt.tab == nil {
					if jt.rowidExtra > 0 {
						x.idx = jt.offset + jt.rowidExtra
						return nil
					}
					return fmt.Errorf("%w: rowid with a join or derived table", ErrUnsupported)
				}
				x.idx = -1
				return nil
			}
			ci := joinColumnIndexAll(jt, x.name)
			if ci < 0 {
				return fmt.Errorf("%w: no such column: %s.%s", ErrNoTable, x.table, x.name)
			}
			x.idx = jt.offset + ci
			if jt.tab != nil && ci < len(jt.tab.Columns) {
				x.coll = jt.tab.Columns[ci].Collate
			}
			return nil
		}
		if isRowidName(x.name) {
			if len(ts) != 1 {
				return fmt.Errorf("%w: unqualified rowid with a join or derived table", ErrUnsupported)
			}
			if ts[0].tab == nil {
				if ts[0].rowidExtra > 0 {
					x.idx = ts[0].offset + ts[0].rowidExtra
					return nil
				}
				return fmt.Errorf("%w: unqualified rowid with a join or derived table", ErrUnsupported)
			}
			x.idx = -1
			return nil
		}
		found := -1
		count := 0
		for _, jt := range ts {
			if ci := joinColumnIndex(&jt, x.name); ci >= 0 {
				found = jt.offset + ci
				count++
			}
		}
		if count == 0 {
			return fmt.Errorf("%w: no such column: %s", ErrNoTable, x.name)
		}
		if count > 1 {
			return fmt.Errorf("%w: ambiguous column: %s", ErrNoTable, x.name)
		}
		x.idx = found
		for _, jt := range ts {
			if found >= jt.offset && found < jt.offset+joinColumnCount(&jt) {
				x.table = jt.alias
			}
			if jt.tab != nil && found >= jt.offset && found < jt.offset+len(jt.tab.Columns) {
				x.coll = jt.tab.Columns[found-jt.offset].Collate
				break
			}
		}
	case *qneg:
		return resolveExprJoin(x.e, ts)
	case *qnot:
		return resolveExprJoin(x.e, ts)
	case *qisnull:
		return resolveExprJoin(x.e, ts)
	case *qisbool:
		return resolveExprJoin(x.e, ts)
	case *qbin:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		if err := resolveExprJoin(x.right, ts); err != nil {
			return err
		}
		if isComparisonOp(x.op) {
			x.leftAff = exprAffinity(x.left, ts)
			x.rightAff = exprAffinity(x.right, ts)
			x.cmpAff = comparisonAffinity(x.leftAff, x.rightAff)
		}
		return nil
	case *qarith:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		return resolveExprJoin(x.right, ts)
	case *qconcat:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		return resolveExprJoin(x.right, ts)
	case *qbit:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		return resolveExprJoin(x.right, ts)
	case *qbitnot:
		return resolveExprJoin(x.e, ts)
	case *inExpr:
		if err := resolveExprJoin(x.left, ts); err != nil {
			return err
		}
		for _, it := range x.list {
			if err := resolveExprJoin(it, ts); err != nil {
				return err
			}
		}
		x.leftAff = exprAffinity(x.left, ts)
		x.cmps = make([]affinity, len(x.list))
		for i, it := range x.list {
			x.cmps[i] = comparisonAffinity(x.leftAff, exprAffinity(it, ts))
		}
		return nil
	case *aggExpr:
		if x.arg != nil {
			if err := resolveExprJoin(x.arg, ts); err != nil {
				return err
			}
		}
		if x.arg2 != nil {
			if err := resolveExprJoin(x.arg2, ts); err != nil {
				return err
			}
		}
		if x.sep != nil {
			if err := resolveExprJoin(x.sep, ts); err != nil {
				return err
			}
		}
		if x.filter != nil {
			if err := resolveExprJoin(x.filter, ts); err != nil {
				return err
			}
		}
		for i := range x.order {
			if err := resolveExprJoin(x.order[i].expr, ts); err != nil {
				return err
			}
		}
	case *funcExpr:
		if isForeignFTSAuxFunc(x.name) && len(x.args) > 0 {
			// An fts3/fts4 auxiliary function called on a full text table: the C library
			// answers with this message rather than resolving the name.
			if c, ok := x.args[0].(*qcol); ok {
				name := c.table
				if name == "" {
					name = c.name
				}
				if jt := findJoinTable(ts, name); jt != nil && jt.fts {
					return fmt.Errorf("unable to use function %s in the requested context", x.name)
				}
			}
		}
		if isFTSAuxFunc(x.name) && len(x.args) > 0 {
			if c, ok := x.args[0].(*qcol); ok {
				name := c.table
				if name == "" {
					name = c.name
				}
				if jt := findJoinTable(ts, name); jt != nil && jt.fts {
					x.ftsTable = name
					for _, a := range x.args[1:] {
						if err := resolveExprJoin(a, ts); err != nil {
							return err
						}
					}
					return nil
				}
			}
		}
		for _, a := range x.args {
			if err := resolveExprJoin(a, ts); err != nil {
				return err
			}
		}
		if strings.EqualFold(x.name, "sqlite_offset") && len(x.args) == 1 {
			c, ok := x.args[0].(*qcol)
			if !ok || c.idx < 0 {
				return nil
			}
			jt := findJoinTable(ts, c.table)
			if jt == nil && c.table == "" {
				for i := range ts {
					width := len(ts[i].names)
					if ts[i].tab != nil {
						width = len(ts[i].tab.Columns)
					}
					if c.idx >= ts[i].offset && c.idx < ts[i].offset+width {
						jt = &ts[i]
						break
					}
				}
			}
			if jt == nil || jt.tab == nil {
				return fmt.Errorf("%w: sqlite_offset needs a table column", ErrSyntax)
			}
			pos := c.idx - jt.offset
			if pos < 0 || pos >= len(jt.tab.Columns) {
				return fmt.Errorf("%w: sqlite_offset needs a table column", ErrSyntax)
			}
			x.offTab, x.offCol, x.offOK = jt.tab, pos, true
		}
	}
	return nil
}

func findJoinTable(ts []joinTable, name string) *joinTable {
	want := foldName(name)
	for i := range ts {
		if ts[i].alias != "" && foldName(ts[i].alias) == want {
			return &ts[i]
		}
		// An explicit alias hides the table name, so a reference to the table
		// name then belongs to an outer query.
		if ts[i].tab != nil && foldName(ts[i].tab.Name) == want &&
			(ts[i].alias == "" || foldName(ts[i].alias) == want) {
			return &ts[i]
		}
	}
	return nil
}

func joinHidden(jt *joinTable, i int) bool {
	return i >= 0 && i < len(jt.hidden) && jt.hidden[i]
}

func joinColumnIndex(jt *joinTable, name string) int {
	i := joinColumnIndexAll(jt, name)
	if i < 0 || joinHidden(jt, i) {
		return -1
	}
	return i
}

func joinColumnIndexAll(jt *joinTable, name string) int {
	want := foldName(name)
	if jt.tab != nil {
		if i := columnIndex(jt.tab, name); i >= 0 {
			return i
		}
		for i, n := range jt.extra {
			if foldName(n) == want {
				return len(jt.tab.Columns) + i
			}
		}
		return -1
	}
	for i, n := range jt.names {
		if foldName(n) == want {
			return i
		}
	}
	for i, n := range jt.extra {
		if foldName(n) == want {
			return len(jt.names) + i
		}
	}
	return -1
}

func resolveExpr(e qexpr, tab *Table) error {
	switch x := e.(type) {
	case *qrow:
		for _, it := range x.items {
			if err := resolveExpr(it, tab); err != nil {
				return err
			}
		}
		return nil
	case *windowExpr:
		for _, a := range x.args {
			if err := resolveExpr(a, tab); err != nil {
				return err
			}
		}
		if x.filter != nil {
			if err := resolveExpr(x.filter, tab); err != nil {
				return err
			}
		}
		for _, p := range x.spec.partition {
			if err := resolveExpr(p, tab); err != nil {
				return err
			}
		}
		for i := range x.spec.order {
			if err := resolveExpr(x.spec.order[i].expr, tab); err != nil {
				return err
			}
		}
		return nil
	case *qcol:
		if x.idx != -2 {
			return nil
		}
		if isRowidName(x.name) {
			x.idx = -1
			return nil
		}
		idx := columnIndex(tab, x.name)
		if idx < 0 {
			return fmt.Errorf("%w: no such column: %s", ErrNoTable, x.name)
		}
		x.idx = idx
		x.table = tab.Name
		x.coll = tab.Columns[idx].Collate
	case *qneg:
		return resolveExpr(x.e, tab)
	case *qnot:
		return resolveExpr(x.e, tab)
	case *qisnull:
		return resolveExpr(x.e, tab)
	case *qisbool:
		return resolveExpr(x.e, tab)
	case *qbin:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		return resolveExpr(x.right, tab)
	case *qarith:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		return resolveExpr(x.right, tab)
	case *qconcat:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		return resolveExpr(x.right, tab)
	case *qbit:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		return resolveExpr(x.right, tab)
	case *qbitnot:
		return resolveExpr(x.e, tab)
	case *inExpr:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		for _, it := range x.list {
			if err := resolveExpr(it, tab); err != nil {
				return err
			}
		}
		return nil
	case *qlike:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		if err := resolveExpr(x.pattern, tab); err != nil {
			return err
		}
		if x.escape != nil {
			return resolveExpr(x.escape, tab)
		}
		return nil
	case *qbetween:
		if err := resolveExpr(x.left, tab); err != nil {
			return err
		}
		if err := resolveExpr(x.lo, tab); err != nil {
			return err
		}
		return resolveExpr(x.hi, tab)
	case *qcast:
		return resolveExpr(x.e, tab)
	case *qcollate:
		return resolveExpr(x.e, tab)
	case *qcase:
		if x.base != nil {
			if err := resolveExpr(x.base, tab); err != nil {
				return err
			}
		}
		for i := range x.whens {
			if err := resolveExpr(x.whens[i].when, tab); err != nil {
				return err
			}
			if err := resolveExpr(x.whens[i].then, tab); err != nil {
				return err
			}
		}
		if x.els != nil {
			return resolveExpr(x.els, tab)
		}
		return nil
	case *aggExpr:
		if x.arg != nil {
			if err := resolveExpr(x.arg, tab); err != nil {
				return err
			}
		}
		if x.arg2 != nil {
			if err := resolveExpr(x.arg2, tab); err != nil {
				return err
			}
		}
		if x.sep != nil {
			if err := resolveExpr(x.sep, tab); err != nil {
				return err
			}
		}
		if x.filter != nil {
			if err := resolveExpr(x.filter, tab); err != nil {
				return err
			}
		}
		for i := range x.order {
			if err := resolveExpr(x.order[i].expr, tab); err != nil {
				return err
			}
		}
	case *funcExpr:
		for _, a := range x.args {
			if err := resolveExpr(a, tab); err != nil {
				return err
			}
		}
		if strings.EqualFold(x.name, "sqlite_offset") && tab != nil && len(x.args) == 1 {
			if c, ok := x.args[0].(*qcol); ok && c.idx >= 0 && c.idx < len(tab.Columns) {
				x.offTab, x.offCol, x.offOK = tab, c.idx, true
			}
		}
	}
	return nil
}

type tokParser struct {
	toks []sqlTok
	pos  int
}

func (p *tokParser) peek() *sqlTok {
	if p.pos >= len(p.toks) {
		return nil
	}
	return &p.toks[p.pos]
}

func (p *tokParser) next() *sqlTok {
	t := p.peek()
	if t != nil {
		p.pos++
	}
	return t
}

func (p *tokParser) word(w string) bool {
	t := p.peek()
	if t != nil && t.kind == tokIdent && strings.EqualFold(t.text, w) {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) peekWord(w string) bool {
	t := p.peek()
	return t != nil && t.kind == tokIdent && strings.EqualFold(t.text, w)
}

func (p *tokParser) peekWordAt(n int, w string) bool {
	if p.pos+n >= len(p.toks) {
		return false
	}
	t := &p.toks[p.pos+n]
	return t.kind == tokIdent && strings.EqualFold(t.text, w)
}

func (p *tokParser) inList() ([]qexpr, error) {
	if !p.punct("(") {
		return nil, fmt.Errorf("%w: expected ( after IN", ErrSyntax)
	}
	if p.punct(")") {
		return nil, nil
	}
	var out []qexpr
	for {
		e, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if p.punct(")") {
			return out, nil
		}
		if !p.punct(",") {
			return nil, fmt.Errorf("%w: expected , or ) in IN list", ErrSyntax)
		}
	}
}

func (p *tokParser) punct(s string) bool {
	t := p.peek()
	if t != nil && t.kind == tokPunct && t.text == s {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) op(s string) bool {
	t := p.peek()
	if t != nil && t.kind == tokOp && t.text == s {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) star() bool {
	t := p.peek()
	if t != nil && t.kind == tokStar {
		p.pos++
		return true
	}
	return false
}

func (p *tokParser) intLit() (int, error) {
	t := p.next()
	if t == nil || t.kind != tokNumber || t.val.Kind != KindInt {
		return 0, fmt.Errorf("%w: integer", ErrSyntax)
	}
	return int(t.val.Int), nil
}

func (p *tokParser) orExpr() (qexpr, error) {
	left, err := p.andExpr()
	if err != nil {
		return nil, err
	}
	for p.word("OR") {
		right, err := p.andExpr()
		if err != nil {
			return nil, err
		}
		left = newBin("OR", left, right)
	}
	return left, nil
}

func (p *tokParser) andExpr() (qexpr, error) {
	left, err := p.cmpExpr()
	if err != nil {
		return nil, err
	}
	for p.word("AND") {
		right, err := p.cmpExpr()
		if err != nil {
			return nil, err
		}
		left = newBin("AND", left, right)
	}
	return left, nil
}

func (p *tokParser) bitExpr() (qexpr, error) {
	left, err := p.arith()
	if err != nil {
		return nil, err
	}
	for {
		op := ""
		for _, cand := range []string{"&", "|", "<<", ">>"} {
			if p.op(cand) {
				op = cand
				break
			}
		}
		if op == "" {
			return left, nil
		}
		r, err := p.arith()
		if err != nil {
			return nil, err
		}
		left = &qbit{op: op, left: left, right: r}
	}
}

func (p *tokParser) cmpExpr() (qexpr, error) {
	left, err := p.bitExpr()
	if err != nil {
		return nil, err
	}
	if p.word("MATCH") {
		right, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		return &qmatches{left: left, pattern: right}, nil
	}
	if p.peekWord("NOT") && p.peekWordAt(1, "IN") {
		p.next()
		p.next()
		items, err := p.inList()
		if err != nil {
			return nil, err
		}
		return &inExpr{left: left, list: items, not: true}, nil
	}
	if p.peekWord("NOT") && p.peekWordAt(1, "REGEXP") {
		p.next()
		p.next()
		right, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		return &qnot{e: &funcExpr{name: "regexp", args: []qexpr{right, left}}}, nil
	}
	if p.word("REGEXP") {
		right, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		return &funcExpr{name: "regexp", args: []qexpr{right, left}}, nil
	}
	if p.word("IN") {
		items, err := p.inList()
		if err != nil {
			return nil, err
		}
		return &inExpr{left: left, list: items}, nil
	}
	if p.word("IS") {
		not := p.word("NOT")
		if p.word("DISTINCT") {
			if !p.word("FROM") {
				return nil, fmt.Errorf("%w: expected FROM after IS DISTINCT", ErrSyntax)
			}
			right, err := p.bitExpr()
			if err != nil {
				return nil, err
			}
			op := "IS DISTINCT FROM"
			if not {
				op = "IS NOT DISTINCT FROM"
			}
			return newBin(op, left, right), nil
		}
		if p.word("TRUE") {
			var e qexpr = &qisbool{e: left, want: true}
			if not {
				e = &qnot{e: e}
			}
			return e, nil
		}
		if p.word("FALSE") {
			var e qexpr = &qisbool{e: left, want: false}
			if not {
				e = &qnot{e: e}
			}
			return e, nil
		}
		if p.word("NULL") {
			return &qisnull{not: not, e: left}, nil
		}
		right, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		op := "IS"
		if not {
			op = "IS NOT"
		}
		return newBin(op, left, right), nil
	}
	not := false
	if p.peekWord("NOT") && (p.peekWordAt(1, "LIKE") || p.peekWordAt(1, "GLOB") || p.peekWordAt(1, "BETWEEN")) {
		p.next()
		not = true
	}
	if p.word("LIKE") || p.word("GLOB") {
		glob := false
		if p.peekWord("GLOB") {
			glob = true
		}
		// p.word already consumed LIKE or GLOB; recover which by token.
		t := p.toks[p.pos-1]
		glob = strings.EqualFold(t.text, "GLOB")
		pat, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		var esc qexpr
		if p.word("ESCAPE") {
			esc, err = p.bitExpr()
			if err != nil {
				return nil, err
			}
		}
		return &qlike{left: left, pattern: pat, escape: esc, glob: glob, not: not}, nil
	}
	if p.word("BETWEEN") {
		lo, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		if !p.word("AND") {
			return nil, fmt.Errorf("%w: expected AND in BETWEEN", ErrSyntax)
		}
		hi, err := p.bitExpr()
		if err != nil {
			return nil, err
		}
		return &qbetween{left: left, lo: lo, hi: hi, not: not}, nil
	}
	t := p.peek()
	if t == nil || t.kind != tokOp {
		return left, nil
	}
	p.next()
	right, err := p.bitExpr()
	if err != nil {
		return nil, err
	}
	return newBin(t.text, left, right), nil
}

func (p *tokParser) arith() (qexpr, error) {
	left, err := p.term()
	if err != nil {
		return nil, err
	}
	for {
		if p.op("+") {
			r, err := p.term()
			if err != nil {
				return nil, err
			}
			left = &qarith{op: "+", kind: arithAdd, left: left, right: r}
			continue
		}
		if p.op("-") {
			r, err := p.term()
			if err != nil {
				return nil, err
			}
			left = &qarith{op: "-", kind: arithSub, left: left, right: r}
			continue
		}
		return left, nil
	}
}

func (p *tokParser) concatLevel() (qexpr, error) {
	left, err := p.operandC()
	if err != nil {
		return nil, err
	}
	for {
		if p.op("->") || p.op("->>") {
			op := p.toks[p.pos-1].text
			r, err := p.operandC()
			if err != nil {
				return nil, err
			}
			name := "__json_arrow"
			if op == "->>" {
				name = "__json_arrow_text"
			}
			left = &funcExpr{name: name, args: []qexpr{left, r}}
			continue
		}
		if p.op("||") {
			r, err := p.operandC()
			if err != nil {
				return nil, err
			}
			left = &qconcat{left: left, right: r}
			continue
		}
		return left, nil
	}
}

func (p *tokParser) term() (qexpr, error) {
	left, err := p.concatLevel()
	if err != nil {
		return nil, err
	}
	for {
		if p.op("*") || p.star() {
			r, err := p.concatLevel()
			if err != nil {
				return nil, err
			}
			left = &qarith{op: "*", kind: arithMul, left: left, right: r}
			continue
		}
		if p.op("/") {
			r, err := p.concatLevel()
			if err != nil {
				return nil, err
			}
			left = &qarith{op: "/", kind: arithDiv, left: left, right: r}
			continue
		}
		if p.op("%") {
			r, err := p.concatLevel()
			if err != nil {
				return nil, err
			}
			left = &qarith{op: "%", kind: arithMod, left: left, right: r}
			continue
		}
		return left, nil
	}
}

func (p *tokParser) operandC() (qexpr, error) {
	e, err := p.operand()
	if err != nil {
		return nil, err
	}
	if p.word("COLLATE") {
		t := p.next()
		if t == nil || t.kind != tokIdent {
			return nil, fmt.Errorf("%w: COLLATE needs a name", ErrSyntax)
		}
		e = &qcollate{e: e, coll: t.text}
	}
	return e, nil
}

func (p *tokParser) operand() (qexpr, error) {
	t := p.next()
	if t == nil {
		return nil, fmt.Errorf("%w: expression", ErrSyntax)
	}
	switch t.kind {
	case tokNumber:
		return &qlit{v: t.val, text: t.text}, nil
	case tokString:
		return &qlit{v: t.val}, nil
	case tokParam:
		// A "?" takes its position; "?5" and a named placeholder keep the number the
		// lexer gave them, which renumbering must not overwrite.
		return &qparam{idx: int(t.val.Int), text: t.text, given: len(t.text) > 1}, nil
	case tokIdent:
		if strings.EqualFold(t.text, "NOT") {
			e, err := p.cmpExpr()
			if err != nil {
				return nil, err
			}
			return &qnot{e: e}, nil
		}
		if strings.EqualFold(t.text, "NULL") {
			return &qlit{v: Null()}, nil
		}
		if strings.EqualFold(t.text, "TRUE") {
			return &qlit{v: Int(1)}, nil
		}
		if strings.EqualFold(t.text, "FALSE") {
			return &qlit{v: Int(0)}, nil
		}
		if strings.EqualFold(t.text, "CASE") {
			return p.caseExpr()
		}
		if strings.EqualFold(t.text, "CAST") && p.punct("(") {
			return p.castExpr()
		}
		if strings.EqualFold(t.text, "CURRENT_DATE") || strings.EqualFold(t.text, "CURRENT_TIME") || strings.EqualFold(t.text, "CURRENT_TIMESTAMP") {
			return &funcExpr{name: strings.ToLower(t.text)}, nil
		}
		if p.punct(".") {
			col := p.next()
			if col == nil || col.kind != tokIdent {
				return nil, fmt.Errorf("%w: qualified column", ErrSyntax)
			}
			return &qcol{table: t.text, name: col.text, idx: -2, qualified: true}, nil
		}
		if isAggregateName(t.text) && p.punct("(") {
			a := &aggExpr{name: strings.ToLower(t.text)}
			if p.word("DISTINCT") {
				a.distinct = true
			} else {
				p.word("ALL")
			}
			if p.star() {
				if a.distinct {
					return nil, fmt.Errorf("%w: DISTINCT with *", ErrSyntax)
				}
				a.star = true
			} else {
				arg, err := p.orExpr()
				if err != nil {
					return nil, err
				}
				a.arg = arg
				if a.name == "group_concat" || a.name == "string_agg" {
					if p.punct(",") {
						if a.distinct {
							return nil, fmt.Errorf("%w: DISTINCT aggregates must have exactly one argument", ErrSyntax)
						}
						a.sep, err = p.orExpr()
						if err != nil {
							return nil, err
						}
					}
				}
				if isPercentileName(a.name) {
					if p.punct(",") {
						a.arg2, err = p.orExpr()
						if err != nil {
							return nil, err
						}
					}
				}
				if a.name == "json_group_object" || a.name == "jsonb_group_object" || a.name == "sha3_agg" {
					if p.punct(",") {
						a.arg2, err = p.orExpr()
						if err != nil {
							return nil, err
						}
					}
				}
				if (a.name == "min" || a.name == "max") && p.punct(",") {
					args := []qexpr{a.arg}
					for {
						next, err := p.orExpr()
						if err != nil {
							return nil, err
						}
						args = append(args, next)
						if p.punct(")") {
							return &funcExpr{name: a.name, args: args}, nil
						}
						if !p.punct(",") {
							return nil, fmt.Errorf("%w: expected , or ) after %s", ErrSyntax, a.name)
						}
					}
				}
			}
			if p.word("ORDER") {
				if !p.word("BY") {
					return nil, fmt.Errorf("%w: expected BY in aggregate ORDER BY", ErrSyntax)
				}
				for {
					o, err := p.aggOrderTerm()
					if err != nil {
						return nil, err
					}
					a.order = append(a.order, o)
					if !p.punct(",") {
						break
					}
				}
			}
			if !p.punct(")") {
				return nil, fmt.Errorf("%w: expected ) after %s", ErrSyntax, a.name)
			}
			if p.word("FILTER") {
				if !p.punct("(") || !p.word("WHERE") {
					return nil, fmt.Errorf("%w: expected FILTER (WHERE ...)", ErrSyntax)
				}
				f, err := p.orExpr()
				if err != nil {
					return nil, err
				}
				if !p.punct(")") {
					return nil, fmt.Errorf("%w: expected ) after FILTER", ErrSyntax)
				}
				a.filter = f
			}
			if p.word("OVER") {
				if len(a.order) > 0 {
					return nil, fmt.Errorf("%w: ORDER BY may not be used with a window aggregate", ErrSyntax)
				}
				if a.distinct {
					return nil, fmt.Errorf("%w: DISTINCT is not supported for window functions", ErrSyntax)
				}
				return p.over(&windowExpr{name: a.name, star: a.star, filter: a.filter, args: func() []qexpr {
					var args []qexpr
					if a.arg != nil {
						args = append(args, a.arg)
					}
					if a.arg2 != nil {
						args = append(args, a.arg2)
					}
					if a.sep != nil {
						args = append(args, a.sep)
					}
					return args
				}()})
			}
			return a, nil
		}
		if p.punct("(") {
			var args []qexpr
			if !p.punct(")") {
				for {
					a, err := p.orExpr()
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					if p.punct(")") {
						break
					}
					if !p.punct(",") {
						return nil, fmt.Errorf("%w: expected , or ) after function argument", ErrSyntax)
					}
				}
			}
			fe := &funcExpr{name: strings.ToLower(t.text), args: args}
			if p.word("OVER") {
				return p.over(&windowExpr{name: fe.name, args: args})
			}
			return fe, nil
		}
		return &qcol{name: t.text, idx: -2}, nil
	case tokOp:
		if t.text == "-" {
			e, err := p.operand()
			if err != nil {
				return nil, err
			}
			// The C library folds a negation of a numeric literal, which decides
			// whether -9223372036854775808 is the smallest integer or a real.
			if lit, ok := e.(*qlit); ok {
				switch lit.v.Kind {
				case KindInt:
					if lit.v.Int > math.MinInt64 {
						return &qlit{v: Int(-lit.v.Int)}, nil
					}
				case KindFloat:
					// A literal of digits too large for int64 became a real, but the
					// C library folds its negation as an integer when the negated
					// digit string itself fits (2^63 is the smallest integer).
					if isAllDigits(lit.text) {
						if n, err := strconv.ParseInt("-"+lit.text, 10, 64); err == nil {
							return &qlit{v: Int(n)}, nil
						}
					}
					return &qlit{v: Float(-lit.v.Float)}, nil
				}
			}
			return &qneg{e: e}, nil
		}
		if t.text == "+" {
			return p.operand()
		}
		if t.text == "~" {
			e, err := p.operand()
			if err != nil {
				return nil, err
			}
			return &qbitnot{e: e}, nil
		}
		return nil, fmt.Errorf("%w: unary %s", ErrSyntax, t.text)
	case tokPunct:
		if t.text == "(" {
			e, err := p.orExpr()
			if err != nil {
				return nil, err
			}
			if p.punct(",") {
				items := []qexpr{e}
				for {
					n, err := p.orExpr()
					if err != nil {
						return nil, err
					}
					items = append(items, n)
					if p.punct(")") {
						return &qrow{items: items}, nil
					}
					if !p.punct(",") {
						return nil, fmt.Errorf("%w: expected , or ) in a row value", ErrSyntax)
					}
				}
			}
			if !p.punct(")") {
				return nil, fmt.Errorf("%w: expected )", ErrSyntax)
			}
			return e, nil
		}
	}
	return nil, fmt.Errorf("%w: expression", ErrSyntax)
}

func (p *tokParser) over(we *windowExpr) (qexpr, error) {
	if p.punct("(") {
		return p.overBody(we)
	}
	t := p.next()
	if t == nil || t.kind != tokIdent {
		return nil, fmt.Errorf("%w: expected window name or ( after OVER", ErrSyntax)
	}
	we.specName = t.text
	return we, nil
}

func (p *tokParser) overBody(we *windowExpr) (qexpr, error) {
	if t := p.peek(); t != nil && t.kind == tokIdent {
		switch strings.ToUpper(t.text) {
		case "PARTITION", "ORDER", "ROWS", "RANGE", "GROUPS", "EXCLUDE", "BETWEEN", "UNBOUNDED", "CURRENT":
		default:
			p.next()
			we.specName = t.text
		}
	}
	if p.word("PARTITION") {
		if !p.word("BY") {
			return nil, fmt.Errorf("%w: expected BY", ErrSyntax)
		}
		for {
			e, err := p.orExpr()
			if err != nil {
				return nil, err
			}
			we.spec.partition = append(we.spec.partition, e)
			if !p.punct(",") {
				break
			}
		}
	}
	if p.word("ORDER") {
		if !p.word("BY") {
			return nil, fmt.Errorf("%w: expected BY", ErrSyntax)
		}
		for {
			e, err := p.orExpr()
			if err != nil {
				return nil, err
			}
			desc := false
			if p.word("DESC") {
				desc = true
			} else {
				p.word("ASC")
			}
			we.spec.order = append(we.spec.order, orderTerm{expr: e, desc: desc})
			if !p.punct(",") {
				break
			}
		}
	}
	if p.word("ROWS") || p.word("RANGE") || p.word("GROUPS") {
		mode := "ROWS"
		last := strings.ToUpper(p.toks[p.pos-1].text)
		if last == "RANGE" {
			mode = "RANGE"
		} else if last == "GROUPS" {
			mode = "GROUPS"
		}
		fr := &windowFrame{mode: mode, start: windowFrameBound{kind: 3}, end: windowFrameBound{kind: 0}}
		if p.word("BETWEEN") {
			start, err := p.windowBound()
			if err != nil {
				return nil, err
			}
			if !p.word("AND") {
				return nil, fmt.Errorf("%w: expected AND in window frame", ErrSyntax)
			}
			end, err := p.windowBound()
			if err != nil {
				return nil, err
			}
			fr.start, fr.end = start, end
		} else {
			start, err := p.windowBound()
			if err != nil {
				return nil, err
			}
			fr.start = start
		}
		if p.word("EXCLUDE") {
			switch {
			case p.word("CURRENT"):
				if !p.word("ROW") {
					return nil, fmt.Errorf("%w: expected ROW after EXCLUDE CURRENT", ErrSyntax)
				}
				fr.exclude = "CURRENT"
			case p.word("GROUP"):
				fr.exclude = "GROUP"
			case p.word("TIES"):
				fr.exclude = "TIES"
			case p.word("NO"):
				if !p.word("OTHERS") {
					return nil, fmt.Errorf("%w: expected OTHERS after EXCLUDE NO", ErrSyntax)
				}
				fr.exclude = "NO OTHERS"
			default:
				return nil, fmt.Errorf("%w: EXCLUDE mode", ErrSyntax)
			}
		}
		if mode == "RANGE" && (fr.start.kind == 1 || fr.start.kind == 2 || fr.end.kind == 1 || fr.end.kind == 2) && len(we.spec.order) != 1 {
			return nil, fmt.Errorf("%w: RANGE with offset requires one ORDER BY expression", ErrSyntax)
		}
		we.spec.frame = fr
	}
	if !p.punct(")") {
		return nil, fmt.Errorf("%w: expected ) after OVER", ErrSyntax)
	}
	return we, nil
}

func (p *tokParser) windowBound() (windowFrameBound, error) {
	if p.word("UNBOUNDED") {
		if p.word("PRECEDING") {
			return windowFrameBound{kind: 3}, nil
		}
		if p.word("FOLLOWING") {
			return windowFrameBound{kind: 4}, nil
		}
		return windowFrameBound{}, fmt.Errorf("%w: UNBOUNDED frame bound", ErrSyntax)
	}
	if p.word("CURRENT") {
		if !p.word("ROW") {
			return windowFrameBound{}, fmt.Errorf("%w: expected ROW", ErrSyntax)
		}
		return windowFrameBound{kind: 0}, nil
	}
	e, err := p.orExpr()
	if err != nil {
		return windowFrameBound{}, err
	}
	v, err := e.eval(0, nil)
	if err != nil || v.Kind != KindInt || v.Int < 0 {
		return windowFrameBound{}, fmt.Errorf("%w: window frame offset must be a non-negative integer", ErrSyntax)
	}
	n := int(v.Int)
	if p.word("PRECEDING") {
		return windowFrameBound{kind: 1, off: n}, nil
	}
	if p.word("FOLLOWING") {
		return windowFrameBound{kind: 2, off: n}, nil
	}
	return windowFrameBound{}, fmt.Errorf("%w: expected PRECEDING or FOLLOWING", ErrSyntax)
}

func (p *tokParser) aggOrderTerm() (orderTerm, error) {
	var o orderTerm
	e, err := p.orExpr()
	if err != nil {
		return o, err
	}
	o.expr = e
	if p.word("DESC") {
		o.desc = true
	} else {
		p.word("ASC")
	}
	if p.word("NULLS") {
		if p.word("FIRST") {
			o.nullsSet, o.nullsFirst = true, true
		} else if p.word("LAST") {
			o.nullsSet = true
		} else {
			return o, fmt.Errorf("%w: expected FIRST or LAST after NULLS", ErrSyntax)
		}
	}
	return o, nil
}

func (p *tokParser) castExpr() (qexpr, error) {
	expr, err := p.orExpr()
	if err != nil {
		return nil, err
	}
	if !p.word("AS") {
		return nil, fmt.Errorf("%w: expected AS in CAST", ErrSyntax)
	}
	var parts []string
	depth := 0
	for {
		t := p.next()
		if t == nil {
			return nil, fmt.Errorf("%w: expected ) after CAST type", ErrSyntax)
		}
		if t.kind == tokPunct && t.text == "(" {
			depth++
			continue
		}
		if t.kind == tokPunct && t.text == ")" {
			if depth == 0 {
				break
			}
			depth--
			continue
		}
		if t.kind == tokPunct && t.text == "," {
			continue
		}
		parts = append(parts, t.text)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: CAST needs a type", ErrSyntax)
	}
	return &qcast{e: expr, typ: castKindForName(strings.Join(parts, " "))}, nil
}

func (p *tokParser) caseExpr() (qexpr, error) {
	c := &qcase{}
	if !p.peekWord("WHEN") {
		base, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		c.base = base
	}
	for p.word("WHEN") {
		w, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		if !p.word("THEN") {
			return nil, fmt.Errorf("%w: expected THEN", ErrSyntax)
		}
		th, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		c.whens = append(c.whens, whenClause{when: w, then: th})
	}
	if p.word("ELSE") {
		e, err := p.orExpr()
		if err != nil {
			return nil, err
		}
		c.els = e
	}
	if !p.word("END") {
		return nil, fmt.Errorf("%w: expected END", ErrSyntax)
	}
	if len(c.whens) == 0 {
		return nil, fmt.Errorf("%w: CASE needs WHEN", ErrSyntax)
	}
	return c, nil
}

func isAggregateName(s string) bool {
	switch strings.ToLower(s) {
	case "count", "sum", "avg", "min", "max", "total", "decimal_sum", "group_concat", "string_agg", "json_group_array", "json_group_object", "jsonb_group_array", "jsonb_group_object",
		"median", "percentile", "percentile_cont", "percentile_disc":
		return true
	}
	return userAggregateName(s)
}
