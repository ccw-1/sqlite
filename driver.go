package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
)

func init() {
	sql.Register("sqlite", &Driver{})
}

// Driver is the database/sql driver. Importing this package registers it under
// the name "sqlite".
type Driver struct{}

var (
	sharedMu sync.Mutex
	shared   = map[string]*sharedDB{}
)

// sharedDB keeps one engine per absolute path. database/sql may open several
// connections for one *sql.DB, and two independent engines on one file would
// not see each other's writes. The mutex serialises access, including a
// transaction for its whole lifetime.
type sharedDB struct {
	// mu is a RWMutex so that two read statements on one engine run at the same
	// time: a query takes it shared, and a write or a transaction takes it
	// exclusively and holds it until it ends, which is what keeps a read from
	// seeing uncommitted rows.
	mu       sync.RWMutex
	db       *DB
	path     string
	refs     int
	tempPath bool
}

func (d *Driver) Open(name string) (driver.Conn, error) {
	_, stream, err := parseDSN(name)
	if err != nil {
		return nil, err
	}
	s, err := acquireShared(name)
	if err != nil {
		return nil, err
	}
	return &driverConn{shared: s, stream: stream}, nil
}

// OpenConnector lets sql.OpenDB and sql.Connector users share the same engine
// registry.
func (d *Driver) OpenConnector(name string) (driver.Connector, error) {
	return &connector{name: name, drv: d}, nil
}

type connector struct {
	name string
	drv  *Driver
}

func (c *connector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.name) }
func (c *connector) Driver() driver.Driver                        { return c.drv }

// parseDSN splits a name into the database path and the connection options. The
// only option is stream=1 (or _stream=1), which makes queries return lazily read
// rows; see DB.QueryStream for the contract that comes with it.
func parseDSN(name string) (path string, stream bool, err error) {
	path = name
	q := ""
	if i := strings.IndexByte(name, '?'); i >= 0 {
		path, q = name[:i], name[i+1:]
	}
	for _, part := range strings.Split(q, "&") {
		if part == "" {
			continue
		}
		key, val := part, ""
		if i := strings.IndexByte(part, '='); i >= 0 {
			key, val = part[:i], part[i+1:]
		}
		switch strings.ToLower(strings.TrimPrefix(key, "_")) {
		case "stream":
			switch strings.ToLower(val) {
			case "1", "true", "on", "yes":
				stream = true
			case "0", "false", "off", "no", "":
				stream = false
			default:
				return "", false, fmt.Errorf("sqlite: bad stream option %q", val)
			}
		default:
			return "", false, fmt.Errorf("sqlite: unknown option %q", key)
		}
	}
	return path, stream, nil
}

func acquireShared(name string) (*sharedDB, error) {
	if name == "" {
		return nil, fmt.Errorf("sqlite: empty database name")
	}
	name, _, err := parseDSN(name)
	if err != nil {
		return nil, err
	}
	path := name
	temp := false
	if name == ":memory:" || name == "" {
		f, err := os.CreateTemp("", "sqlite-mem-*.db")
		if err != nil {
			return nil, err
		}
		path = f.Name()
		f.Close()
		os.Remove(path)
		temp = true
	} else {
		abs, err := filepath.Abs(name)
		if err != nil {
			return nil, err
		}
		path = abs
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s := shared[path]; s != nil {
		s.refs++
		return s, nil
	}
	st, err := os.Stat(path)
	var db *DB
	switch {
	case os.IsNotExist(err):
		db, err = Create(path, Options{})
	case err != nil:
		return nil, err
	case st.Size() == 0 && !hasLiveSidecar(path):
		db, err = Create(path, Options{Overwrite: true})
	default:
		db, err = Open(path)
	}
	if err != nil {
		return nil, err
	}
	s := &sharedDB{db: db, path: path, refs: 1, tempPath: temp}
	shared[path] = s
	return s, nil
}

// hasLiveSidecar reports whether a zero-byte database file has a write-ahead log or a
// rollback journal with content. Such a file is not empty: the log can hold the whole
// database, and Create with Overwrite would delete it.
func hasLiveSidecar(path string) bool {
	for _, suffix := range []string{"-wal", "-journal"} {
		if st, err := os.Stat(path + suffix); err == nil && st.Size() > 0 {
			return true
		}
	}
	return false
}

func releaseShared(s *sharedDB) error {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	s.refs--
	if s.refs > 0 {
		return nil
	}
	delete(shared, s.path)
	err := s.db.Close()
	if s.tempPath {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
			os.Remove(s.path + suffix)
		}
	}
	return err
}

type driverConn struct {
	shared   *sharedDB
	closed   bool
	activeTx *Tx
	// stream makes queries return lazily read rows (the DSN stream=1 option).
	stream bool
}

func (c *driverConn) Prepare(query string) (driver.Stmt, error) {
	return &driverStmt{conn: c, query: query}, nil
}

func (c *driverConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.Prepare(query)
}

func (c *driverConn) Exec(query string, args []driver.Value) (driver.Result, error) {
	return c.execContext(context.Background(), query, args)
}

func (c *driverConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	return c.queryContext(context.Background(), query, args)
}

func (c *driverConn) execContext(ctx context.Context, query string, args []driver.Value) (driver.Result, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return c.ExecContext(ctx, query, named)
}

func (c *driverConn) queryContext(ctx context.Context, query string, args []driver.Value) (driver.Rows, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return c.QueryContext(ctx, query, named)
}

func (c *driverConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Isolation != driver.IsolationLevel(0) && opts.Isolation != driver.IsolationLevel(sql.LevelSerializable) {
		return nil, fmt.Errorf("sqlite: unsupported isolation level %d", opts.Isolation)
	}
	return c.begin(ctx)
}

func (c *driverConn) ResetSession(context.Context) error {
	if c.activeTx != nil {
		_ = c.activeTx.Rollback()
		c.activeTx = nil
		c.shared.mu.Unlock()
	}
	return nil
}

func (c *driverConn) IsValid() bool { return !c.closed }

func (c *driverConn) CheckNamedValue(nv *driver.NamedValue) error {
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

func (c *driverConn) Close() error {
	if c.closed {
		return nil
	}
	if c.activeTx != nil {
		c.activeTx.Rollback()
		c.activeTx = nil
		c.shared.mu.Unlock()
	}
	c.closed = true
	return releaseShared(c.shared)
}

func (c *driverConn) Begin() (driver.Tx, error) {
	return c.begin(context.Background())
}

func (c *driverConn) begin(ctx context.Context) (driver.Tx, error) {
	if c.activeTx != nil {
		return nil, ErrBusy
	}
	if err := lockCtx(ctx, &c.shared.mu, true); err != nil {
		return nil, err
	}
	tx, err := c.shared.db.Begin()
	if err != nil {
		c.shared.mu.Unlock()
		return nil, err
	}
	c.activeTx = tx
	return &driverTx{conn: c, tx: tx}, nil
}

func (c *driverConn) Ping(context.Context) error { return nil }

func (c *driverConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Every driver connection shares one engine per path, so a SQL level BEGIN would
	// belong to all of them. database/sql owns transactions through Begin/BeginTx,
	// and savepoints belong to that transaction, so the verbs are refused here with a
	// hint rather than silently shared.
	if v := sqlTransactionVerb(query); v != "" {
		if c.activeTx == nil {
			return nil, fmt.Errorf("%w: %s through database/sql, use Begin/BeginTx", ErrUnsupported, v)
		}
		// Inside a database/sql transaction the savepoint verbs belong to it, but
		// ending it is database/sql's decision.
		if v == "BEGIN" || v == "COMMIT" || v == "ROLLBACK" && !rollbackToSavepoint(query) {
			return nil, fmt.Errorf("%w: %s inside a database/sql transaction, use Commit or Rollback", ErrUnsupported, v)
		}
	}
	vals := namedToAny(query, args)
	if c.activeTx != nil {
		res, err := c.activeTx.ExecArgs(query, vals...)
		if err != nil {
			return nil, err
		}
		return driverResult{lastID: res.LastInsertRowid, affected: res.RowsAffected}, nil
	}
	if err := lockCtx(ctx, &c.shared.mu, true); err != nil {
		return nil, err
	}
	defer c.shared.mu.Unlock()
	res, err := c.shared.db.ExecArgs(query, vals...)
	if err != nil {
		return nil, err
	}
	return driverResult{lastID: res.LastInsertRowid, affected: res.RowsAffected}, nil
}

// lockCtx takes mu, exclusively when write is set, and gives up when ctx is done. A
// transaction holds the engine for its whole life, so a statement on another pooled
// connection waits behind it; without this the wait could not be cancelled, and a
// program that starts a query while it still holds a transaction would hang for good.
// A context that can never be done blocks as before.
func lockCtx(ctx context.Context, mu *sync.RWMutex, write bool) error {
	try := mu.TryRLock
	if write {
		try = mu.TryLock
	}
	if try() {
		return nil
	}
	if ctx.Done() == nil {
		if write {
			mu.Lock()
		} else {
			mu.RLock()
		}
		return nil
	}
	delay := 100 * time.Microsecond
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if try() {
			return nil
		}
		if delay < 5*time.Millisecond {
			delay *= 2
		}
	}
}

// rollbackToSavepoint reports a ROLLBACK TO [SAVEPOINT] statement.
func rollbackToSavepoint(sql string) bool {
	j := skipSpace(skipSQLComments(sql), len("ROLLBACK"))
	return hasWordAt(sql, j, "TO")
}

func (c *driverConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vals := namedToAny(query, args)
	if c.activeTx != nil {
		rows, err := c.activeTx.Query(query, vals...)
		if err != nil {
			return nil, err
		}
		return &driverRows{rows: rows}, nil
	}
	// Reads share the engine, so a program with several connections gets parallel
	// reads. A write or an open transaction holds the lock exclusively, so a read
	// never sees uncommitted rows.
	if err := lockCtx(ctx, &c.shared.mu, false); err != nil {
		return nil, err
	}
	if c.stream {
		rows, err := c.shared.db.QueryStream(query, vals...)
		if err != nil {
			c.shared.mu.RUnlock()
			return nil, err
		}
		if rows.stream != nil {
			// The rows hold the engine until they are closed or drained.
			return &driverRows{rows: rows, unlock: c.shared.mu.RUnlock}, nil
		}
		c.shared.mu.RUnlock()
		return &driverRows{rows: rows}, nil
	}
	defer c.shared.mu.RUnlock()
	rows, err := c.shared.db.Query(query, vals...)
	if err != nil {
		return nil, err
	}
	return &driverRows{rows: rows}, nil
}

var (
	_ driver.Driver                         = (*Driver)(nil)
	_ driver.DriverContext                  = (*Driver)(nil)
	_ driver.Connector                      = (*connector)(nil)
	_ driver.Conn                           = (*driverConn)(nil)
	_ driver.ConnPrepareContext             = (*driverConn)(nil)
	_ driver.ConnBeginTx                    = (*driverConn)(nil)
	_ driver.Execer                         = (*driverConn)(nil)
	_ driver.ExecerContext                  = (*driverConn)(nil)
	_ driver.Queryer                        = (*driverConn)(nil)
	_ driver.QueryerContext                 = (*driverConn)(nil)
	_ driver.Pinger                         = (*driverConn)(nil)
	_ driver.SessionResetter                = (*driverConn)(nil)
	_ driver.Validator                      = (*driverConn)(nil)
	_ driver.NamedValueChecker              = (*driverConn)(nil)
	_ driver.Stmt                           = (*driverStmt)(nil)
	_ driver.StmtExecContext                = (*driverStmt)(nil)
	_ driver.StmtQueryContext               = (*driverStmt)(nil)
	_ driver.Tx                             = (*driverTx)(nil)
	_ driver.Rows                           = (*driverRows)(nil)
	_ driver.RowsNextResultSet              = (*driverRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*driverRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*driverRows)(nil)
	_ driver.RowsColumnTypeLength           = (*driverRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*driverRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*driverRows)(nil)
)

type driverStmt struct {
	conn  *driverConn
	query string
}

func (s *driverStmt) Close() error  { return nil }
func (s *driverStmt) NumInput() int { return -1 }

func (s *driverStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.execContext(context.Background(), args)
}

func (s *driverStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.queryContext(context.Background(), args)
}

func (s *driverStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.ExecContext(ctx, s.query, args)
}

func (s *driverStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.QueryContext(ctx, s.query, args)
}

func (s *driverStmt) execContext(ctx context.Context, args []driver.Value) (driver.Result, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.conn.ExecContext(ctx, s.query, named)
}

func (s *driverStmt) queryContext(ctx context.Context, args []driver.Value) (driver.Rows, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.conn.QueryContext(ctx, s.query, named)
}

type driverTx struct {
	conn *driverConn
	tx   *Tx
	done bool
}

func (t *driverTx) Commit() error {
	if t.done {
		return driver.ErrBadConn
	}
	t.done = true
	err := t.tx.Commit()
	t.conn.activeTx = nil
	t.conn.shared.mu.Unlock()
	return err
}

func (t *driverTx) Rollback() error {
	if t.done {
		return driver.ErrBadConn
	}
	t.done = true
	err := t.tx.Rollback()
	t.conn.activeTx = nil
	t.conn.shared.mu.Unlock()
	return err
}

type driverResult struct {
	lastID   int64
	affected int64
}

func (r driverResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r driverResult) RowsAffected() (int64, error) { return r.affected, nil }

type driverRows struct {
	rows *Rows
	done bool
	// unlock releases the shared engine when the rows were streamed.
	unlock func()
}

// release runs the unlock once, on Close or at the end of the result.
func (r *driverRows) release() {
	if r.unlock != nil {
		r.unlock()
		r.unlock = nil
	}
}

func (r *driverRows) Columns() []string { return r.rows.Columns() }

func (r *driverRows) firstValue(i int) (Value, bool) { return r.rows.firstValueAt(i) }

func (r *driverRows) ColumnTypeDatabaseTypeName(i int) string {
	v, ok := r.firstValue(i)
	if !ok {
		return ""
	}
	switch v.Kind {
	case KindInt:
		return "INTEGER"
	case KindFloat:
		return "REAL"
	case KindText:
		return "TEXT"
	case KindBlob:
		return "BLOB"
	case KindNull:
		return "NULL"
	}
	return ""
}

func (r *driverRows) ColumnTypeScanType(i int) reflect.Type {
	v, ok := r.firstValue(i)
	if !ok {
		return reflect.TypeOf((*any)(nil)).Elem()
	}
	switch v.Kind {
	case KindInt:
		return reflect.TypeOf(int64(0))
	case KindFloat:
		return reflect.TypeOf(float64(0))
	case KindText:
		return reflect.TypeOf("")
	case KindBlob:
		return reflect.TypeOf([]byte(nil))
	}
	return reflect.TypeOf((*any)(nil)).Elem()
}

func (r *driverRows) ColumnTypeNullable(int) (nullable, ok bool)   { return true, true }
func (r *driverRows) ColumnTypeLength(int) (length int64, ok bool) { return 0, false }
func (r *driverRows) ColumnTypePrecisionScale(int) (precision, scale int64, ok bool) {
	return 0, 0, false
}

func (r *driverRows) HasNextResultSet() bool { return false }
func (r *driverRows) NextResultSet() error   { return io.EOF }

func (r *driverRows) Close() error {
	if r.done {
		r.release()
		return nil
	}
	r.done = true
	err := r.rows.Close()
	r.release()
	return err
}

func (r *driverRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	if !r.rows.Next() {
		r.done = true
		err := r.rows.Err()
		r.release()
		if err != nil {
			return err
		}
		return io.EOF
	}
	vals := r.rows.Values()
	if len(dest) != len(vals) {
		return fmt.Errorf("sqlite: %d destinations for %d columns", len(dest), len(vals))
	}
	for i, v := range vals {
		dest[i] = driverValue(v)
	}
	return nil
}

// namedToAny turns driver arguments into positional values. With sql.Named
// arguments the names are mapped through the statement's parameters, and a
// parameter that is not supplied stays NULL.
func namedToAny(sql string, args []driver.NamedValue) []any {
	anyNamed := false
	for _, a := range args {
		if a.Name != "" {
			anyNamed = true
			break
		}
	}
	if !anyNamed {
		out := make([]any, len(args))
		for i, a := range args {
			out[i] = a.Value
		}
		return out
	}
	byName := paramNameIndex(sql)
	max := 0
	for _, r := range scanParamRefs(sql) {
		if r.idx > max {
			max = r.idx
		}
	}
	if max < len(args) {
		max = len(args)
	}
	out := make([]any, max)
	for _, a := range args {
		if a.Name == "" {
			if a.Ordinal >= 1 && a.Ordinal <= len(out) {
				out[a.Ordinal-1] = a.Value
			}
			continue
		}
		name := strings.TrimLeft(a.Name, ":@$")
		if idx, ok := byName[name]; ok && idx >= 1 && idx <= len(out) {
			out[idx-1] = a.Value
		}
	}
	return out
}
