package sqlite

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Result describes one statement executed by Exec.
type Result struct {
	RowsAffected    int64
	LastInsertRowid int64
}

// Exec runs one or more SQL statements through the SQL front end, plus empty
// statements. The low-level table API remains available for direct access.
func (db *DB) Exec(sql string) (Result, error) {
	var res Result
	for _, stmt := range splitStatements(sql) {
		r, err := db.execOuter(stmt)
		if err != nil {
			db.recordStatement(stmt, r)
			return res, err
		}
		db.recordStatement(stmt, r)
		res.RowsAffected += r.RowsAffected
		if r.LastInsertRowid != 0 {
			res.LastInsertRowid = r.LastInsertRowid
		}
	}
	return res, nil
}

func (db *DB) execOuter(stmt string) (Result, error) {
	// A contentless full text table the C library created is written before anything else
	// looks at the statement: its rows can only be named by rowid, and the statement must
	// not reach the virtual table path, which has no storage to change.
	if res, ok, err := db.ftsContentlessDMLSQL(stmt); err != nil || ok {
		return res, err
	}
	stmt = skipSQLComments(stmt)
	stmt = strings.TrimSpace(stmt)
	if stmt == "" {
		return Result{}, nil
	}
	if db.queryOnly != 0 && isWriteStatement(stmt) && !isTransactionControl(stmt) {
		return Result{}, ErrReadOnly
	}
	if dml, _, ok := splitReturning(stmt); ok &&
		(hasWordAt(dml, 0, "INSERT") || hasWordAt(dml, 0, "UPDATE") || hasWordAt(dml, 0, "DELETE")) {
		return db.execOuter(dml)
	}
	if tmp, ok := db.tempTarget(stmt); ok {
		return tmp.Exec(stmt)
	}
	if hasWordAt(stmt, 0, "ANALYZE") {
		if name, err := parseAnalyze(stmt); err == nil {
			if _, ok := analyzeTempTarget(name); ok {
				return Result{}, db.Analyze(stmt)
			}
		}
	}
	if isMasterDML(stmt) && db.writableSchema != 0 {
		if db.sqlTx != nil {
			return db.sqlTx.execOne(stmt)
		}
		return db.execMasterDML(stmt)
	}
	if res, ok, ferr := db.ftsContentlessInsertSQL(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if res, handled, rerr := db.rtreeNodeDML(stmt); rerr != nil {
		return Result{}, rerr
	} else if handled {
		return res, nil
	}
	if shadow, ok, rerr := db.rtreeDMLTarget(stmt); rerr != nil {
		return Result{}, rerr
	} else if ok {
		rewritten := replaceZipTarget(stmt, shadow)
		if db.sqlTx != nil {
			return db.sqlTx.execOne(rewritten)
		}
		return db.execOne(rewritten)
	}
	if res, ok, ferr := db.ftsExplicitRowidInsert(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if res, ok, ferr := db.ftsCommand(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if ok, derr := db.updateDBPage(stmt); derr != nil {
		return Result{}, derr
	} else if ok {
		return Result{RowsAffected: 1}, nil
	}
	if rewritten, ok, ferr := db.ftsDMLTarget(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		if db.sqlTx != nil {
			return db.sqlTx.execOne(rewritten)
		}
		return db.execOne(rewritten)
	}
	if tab, ok := db.zipfileTarget(stmt); ok {
		if db.sqlTx != nil {
			return db.sqlTx.execOne(stmt)
		}
		return db.execZipfileDML(stmt, tab)
	}
	if path, name, ok, err := parseAttach(stmt); ok {
		if err != nil {
			return Result{}, err
		}
		return Result{}, db.Attach(path, name)
	}
	if hasWordAt(stmt, 0, "WITH") {
		expanded, err := db.expandCTE(stmt)
		if err != nil {
			return Result{}, err
		}
		if expanded == stmt {
			return Result{}, fmt.Errorf("%w: WITH statement", ErrUnsupported)
		}
		return db.execOuter(expanded)
	}
	if name, ok, err := parseDetach(stmt); ok {
		if err != nil {
			return Result{}, err
		}
		return Result{}, db.Detach(name)
	}
	if path, into, err := parseVacuumInto(stmt); into {
		if err != nil {
			return Result{}, err
		}
		return Result{}, db.VacuumInto(path)
	}
	if hasWordAt(stmt, 0, "VACUUM") {
		return Result{}, db.Vacuum()
	}
	if rewritten, ad, ok, err := db.attachedTarget(stmt); ok {
		if err != nil {
			return Result{}, err
		}
		if ad == db {
			if db.sqlTx != nil {
				return db.sqlTx.execOne(rewritten)
			}
			return db.execOne(rewritten)
		}
		if db.sqlTx != nil {
			return db.attachedWrite(ad, rewritten)
		}
		return ad.Exec(rewritten)
	}
	if rewritten, ad, ok, err := db.attachedDDL(stmt); ok {
		if err != nil {
			return Result{}, err
		}
		if ad == db {
			if db.sqlTx != nil {
				return db.sqlTx.execOne(rewritten)
			}
			return db.execOne(rewritten)
		}
		if db.sqlTx != nil {
			return db.attachedWrite(ad, rewritten)
		}
		return ad.Exec(rewritten)
	}
	if hasWordAt(stmt, 0, "ROLLBACK") {
		i := skipSpace(stmt, len("ROLLBACK"))
		if hasWordAt(stmt, i, "TO") {
			if db.sqlTx == nil {
				return Result{}, fmt.Errorf("%w: no transaction is active", ErrBusy)
			}
			j := skipSpace(stmt, i+2)
			if hasWordAt(stmt, j, "SAVEPOINT") {
				j = skipSpace(stmt, j+len("SAVEPOINT"))
			}
			name, _, err := scanName(stmt, j)
			if err != nil {
				return Result{}, err
			}
			if err := db.sqlTx.rollbackToSavepoint(name); err != nil {
				return Result{}, err
			}
			for _, tx := range db.attachedTxs {
				if err := tx.rollbackToSavepoint(name); err != nil {
					return Result{}, err
				}
			}
			return Result{}, nil
		}
	}
	switch sqlTransactionVerb(stmt) {
	case "BEGIN":
		if db.sqlTx != nil {
			return Result{}, fmt.Errorf("%w: cannot start a transaction within a transaction", ErrBusy)
		}
		tx, err := db.Begin()
		if err != nil {
			return Result{}, err
		}
		db.sqlTx = tx
		db.sqlTxImplicit = false
		return Result{}, nil
	case "COMMIT":
		if db.sqlTx == nil {
			return Result{}, fmt.Errorf("%w: cannot commit - no transaction is active", ErrBusy)
		}
		return Result{}, db.commitSQLTx()
	case "ROLLBACK":
		if db.sqlTx == nil {
			return Result{}, fmt.Errorf("%w: cannot rollback - no transaction is active", ErrBusy)
		}
		return Result{}, db.rollbackSQLTx()
	case "SAVEPOINT":
		name, _, err := scanName(stmt, skipSpace(stmt, len("SAVEPOINT")))
		if err != nil {
			return Result{}, err
		}
		if db.sqlTx == nil {
			tx, err := db.Begin()
			if err != nil {
				return Result{}, err
			}
			db.sqlTx = tx
			// SQLite commits this transaction when its outermost savepoint is
			// released; a transaction opened by BEGIN is not committed that way.
			db.sqlTxImplicit = true
		}
		if err := db.sqlTx.savepoint(name); err != nil {
			return Result{}, err
		}
		for _, tx := range db.attachedTxs {
			if err := tx.savepoint(name); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	case "RELEASE":
		if db.sqlTx == nil {
			return Result{}, fmt.Errorf("%w: no transaction is active", ErrBusy)
		}
		j := skipSpace(stmt, len("RELEASE"))
		if hasWordAt(stmt, j, "SAVEPOINT") {
			j = skipSpace(stmt, j+len("SAVEPOINT"))
		}
		name, _, err := scanName(stmt, j)
		if err != nil {
			return Result{}, err
		}
		if err := db.sqlTx.releaseSavepoint(name); err != nil {
			return Result{}, err
		}
		for _, tx := range db.attachedTxs {
			if err := tx.releaseSavepoint(name); err != nil {
				return Result{}, err
			}
		}
		if len(db.sqlTx.savepoints) == 0 && db.sqlTxImplicit {
			return Result{}, db.commitSQLTx()
		}
		return Result{}, nil
	}
	if db.sqlTx != nil {
		return db.sqlTx.execOne(stmt)
	}
	return db.execOne(stmt)
}

// commitSQLTx commits the SQL level transaction: attached databases first, then
// this one, two phase where ATTACH is involved.
func (db *DB) commitSQLTx() error {
	tx := db.sqlTx
	if err := db.prepareAttached2PC(); err != nil {
		db.sqlTx = nil
		db.sqlTxImplicit = false
		_ = tx.Rollback()
		return err
	}
	if err := db.commitAttached(); err != nil {
		db.sqlTx = nil
		db.sqlTxImplicit = false
		_ = tx.Rollback()
		return err
	}
	db.sqlTx = nil
	db.sqlTxImplicit = false
	if err := tx.Commit(); err != nil {
		return err
	}
	db.finishAttached2PC()
	return nil
}

// rollbackSQLTx discards the SQL level transaction.
func (db *DB) rollbackSQLTx() error {
	tx := db.sqlTx
	db.sqlTx = nil
	db.sqlTxImplicit = false
	_ = db.rollbackAttached()
	return tx.Rollback()
}

func isWriteStatement(stmt string) bool {
	stmt = skipSQLComments(stmt)
	for _, w := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "ALTER", "VACUUM", "ANALYZE", "REINDEX", "ATTACH", "DETACH"} {
		if hasWordAt(stmt, 0, w) {
			return true
		}
	}
	return false
}

func isTransactionControl(stmt string) bool {
	v := sqlTransactionVerb(stmt)
	return v == "BEGIN" || v == "COMMIT" || v == "ROLLBACK" || v == "SAVEPOINT" || v == "RELEASE"
}

func sqlTransactionVerb(stmt string) string {
	stmt = skipSQLComments(stmt)
	for _, v := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE", "END"} {
		if hasWordAt(stmt, 0, v) {
			if v == "END" {
				return "COMMIT"
			}
			return v
		}
	}
	return ""
}

func (db *DB) execOne(stmt string) (Result, error) {
	stmt = skipSQLComments(stmt)
	if stmt == "" {
		return Result{}, nil
	}
	if hasWordAt(stmt, 0, "PRAGMA") {
		return db.execPragma(stmt)
	}
	if hasWordAt(stmt, 0, "REPLACE") {
		i := skipSpace(stmt, len("REPLACE"))
		if hasWordAt(stmt, i, "INTO") {
			stmt = "INSERT OR REPLACE " + strings.TrimSpace(stmt[len("REPLACE"):])
		}
	}
	if hasWordAt(stmt, 0, "CREATE") && hasWordAt(stmt, skipSpace(stmt, len("CREATE")), "TEMP") || hasWordAt(stmt, 0, "CREATE") && hasWordAt(stmt, skipSpace(stmt, len("CREATE")), "TEMPORARY") {
		return Result{}, db.CreateTempTable(stmt)
	}
	if hasWordAt(stmt, 0, "CREATE") {
		if hasWordAt(stmt, 0, "CREATE") && hasWordAt(stmt, skipSpace(stmt, len("CREATE")), "VIRTUAL") {
			return Result{}, db.CreateVirtualTable(stmt)
		}
		if isCreateTableAs(stmt) {
			return Result{}, db.CreateTableAs(stmt)
		}
		if isCreateView(stmt) {
			if _, err := db.CreateView(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if isCreateTrigger(stmt) {
			if _, err := db.CreateTrigger(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if isCreateIndex(stmt) {
			if _, err := db.CreateIndex(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if _, err := db.CreateTable(stmt); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	var corr []corrSub
	if hasWordAt(stmt, 0, "INSERT") || hasWordAt(stmt, 0, "UPDATE") || hasWordAt(stmt, 0, "DELETE") {
		allow := !hasWordAt(stmt, 0, "INSERT")
		expanded, err := expandSubqueries(stmt, func(inner string) (*Rows, error) { return db.Query(inner) }, allow, &corr)
		if err != nil {
			return Result{}, err
		}
		stmt = expanded
	}
	if hasWordAt(stmt, 0, "INSERT") {
		return db.execInsert(stmt)
	}
	if hasWordAt(stmt, 0, "UPDATE") {
		return db.execUpdate(stmt, corr)
	}
	if hasWordAt(stmt, 0, "DELETE") {
		return db.execDelete(stmt, corr)
	}
	if hasWordAt(stmt, 0, "ALTER") {
		if isAlterTable(stmt) {
			if isAlterRenameColumn(stmt) {
				return Result{}, db.AlterTableRenameColumn(stmt)
			}
			if isAlterRename(stmt) {
				return Result{}, db.AlterTableRename(stmt)
			}
			if isAlterDropColumn(stmt) {
				return Result{}, db.AlterTableDropColumn(stmt)
			}
			return Result{}, db.AlterTableAddColumn(stmt)
		}
		return Result{}, fmt.Errorf("%w: ALTER statement", ErrUnsupported)
	}
	if hasWordAt(stmt, 0, "ANALYZE") {
		return Result{}, db.Analyze(stmt)
	}
	if hasWordAt(stmt, 0, "REINDEX") {
		return Result{}, db.Reindex(stmt)
	}
	if hasWordAt(stmt, 0, "DROP") {
		switch {
		case isDropView(stmt):
			return Result{}, db.DropView(stmt)
		case isDropTable(stmt):
			return Result{}, db.DropTable(stmt)
		case isDropIndex(stmt):
			return Result{}, db.DropIndex(stmt)
		case isDropTrigger(stmt):
			return Result{}, db.DropTrigger(stmt)
		default:
			return Result{}, fmt.Errorf("%w: DROP statement", ErrUnsupported)
		}
	}
	return Result{}, fmt.Errorf("%w: statement starts with %.20q", ErrSyntax, stmt)
}

// splitStatements separates SQL on semicolons outside strings, quoted names
// and comments. It is intentionally small: this entry point executes one simple
// statement at a time.
func splitStatements(sql string) []string {
	var out []string
	start := 0
	for start < len(sql) {
		for start < len(sql) && (sql[start] == ';' || sql[start] == ' ' || sql[start] == '\t' || sql[start] == '\n' || sql[start] == '\r') {
			start++
		}
		if start >= len(sql) {
			break
		}
		trigger := stmtIsTrigger(sql[start:])
		beginDepth, caseDepth := 0, 0
		i := start
		split := false
		for i < len(sql) {
			c := sql[i]
			if c == '\'' || c == '"' || c == '`' {
				q := c
				i++
				for i < len(sql) {
					if sql[i] == q {
						if i+1 < len(sql) && sql[i+1] == q {
							i += 2
							continue
						}
						break
					}
					i++
				}
				i++
				continue
			}
			if c == '[' {
				i++
				for i < len(sql) && sql[i] != ']' {
					i++
				}
				i++
				continue
			}
			if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
				continue
			}
			if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
				i += 2
				for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
					i++
				}
				i += 2
				continue
			}
			if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
				j := i
				for j < len(sql) && (sql[j] == '_' || sql[j] == '$' || sql[j] >= '0' && sql[j] <= '9' || sql[j] >= 'A' && sql[j] <= 'Z' || sql[j] >= 'a' && sql[j] <= 'z' || sql[j] >= 0x80) {
					j++
				}
				if trigger {
					word := sql[i:j]
					switch {
					case strings.EqualFold(word, "BEGIN"):
						beginDepth++
					case strings.EqualFold(word, "CASE"):
						caseDepth++
					case strings.EqualFold(word, "END"):
						if caseDepth > 0 {
							caseDepth--
						} else if beginDepth > 0 {
							beginDepth--
						}
					}
				}
				i = j
				continue
			}
			if c == ';' {
				if !trigger || (beginDepth == 0 && caseDepth == 0) {
					if s := strings.TrimSpace(sql[start:i]); s != "" {
						out = append(out, s)
					}
					start = i + 1
					split = true
					break
				}
			}
			i++
		}
		if !split {
			if s := strings.TrimSpace(sql[start:]); s != "" {
				out = append(out, s)
			}
			break
		}
	}
	return out
}

func stmtIsTrigger(s string) bool {
	i := skipSpace(s, 0)
	if !hasWordAt(s, i, "CREATE") {
		return false
	}
	i = skipSpace(s, i+6)
	if hasWordAt(s, i, "TEMPORARY") {
		i = skipSpace(s, i+len("TEMPORARY"))
		if hasWordAt(s, i, "TRIGGER") {
			return true
		}
	} else if hasWordAt(s, i, "TEMP") {
		i = skipSpace(s, i+len("TEMP"))
		if hasWordAt(s, i, "TRIGGER") {
			return true
		}
	}
	return hasWordAt(s, i, "TRIGGER")
}

func (db *DB) execInsert(sql string) (Result, error) {
	s := sql
	s, upsert, splitErr := splitInsertUpsert(s)
	if splitErr != nil {
		return Result{}, splitErr
	}
	i := skipSpace(s, 0)
	if !hasWordAt(s, i, "INSERT") {
		return Result{}, fmt.Errorf("%w: expected INSERT", ErrSyntax)
	}
	i = skipSpace(s, i+6)
	ignore := false
	replace := false
	fail := false
	rollback := false
	if hasWordAt(s, i, "OR") {
		i = skipSpace(s, i+2)
		switch {
		case hasWordAt(s, i, "IGNORE"):
			ignore = true
			i = skipSpace(s, i+6)
		case hasWordAt(s, i, "REPLACE"):
			replace = true
			i = skipSpace(s, i+7)
		case hasWordAt(s, i, "ABORT"):
			i = skipSpace(s, i+5)
		case hasWordAt(s, i, "FAIL"):
			fail = true
			i = skipSpace(s, i+4)
		case hasWordAt(s, i, "ROLLBACK"):
			rollback = true
			i = skipSpace(s, i+8)
		default:
			return Result{}, fmt.Errorf("%w: INSERT OR", ErrUnsupported)
		}
	}
	_ = rollback
	if !hasWordAt(s, i, "INTO") {
		return Result{}, fmt.Errorf("%w: expected INTO", ErrSyntax)
	}
	i = skipSpace(s, i+4)
	name, i, err := scanName(s, i)
	if err != nil {
		return Result{}, err
	}
	tab, err := db.Table(name)
	isView := false
	if err != nil {
		if v := db.viewLookup(name); v != nil {
			tab, err = db.viewTable(v)
			isView = true
		}
		if err != nil {
			return Result{}, err
		}
	}
	i = skipSpace(s, i)
	var colNames []string
	if i < len(s) && s[i] == '(' {
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return Result{}, err
		}
		for _, part := range splitTopLevel(body) {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			n, _, e := scanName(p, 0)
			if e != nil {
				return Result{}, e
			}
			colNames = append(colNames, n)
		}
		i = skipSpace(s, i)
	}
	if hasWordAt(s, i, "DEFAULT") {
		i = skipSpace(s, i+7)
		if !hasWordAt(s, i, "VALUES") {
			return Result{}, fmt.Errorf("%w: expected VALUES after DEFAULT", ErrSyntax)
		}
		return db.execInsertDefault(name, tab)
	}
	if hasWordAt(s, i, "SELECT") || hasWordAt(s, i, "WITH") {
		return db.execInsertSelect(name, tab, colNames, s[i:], ignore, upsert)
	}
	if !hasWordAt(s, i, "VALUES") {
		return Result{}, fmt.Errorf("%w: INSERT requires VALUES or SELECT", ErrUnsupported)
	}
	i = skipSpace(s, i+6)
	var batch [][]Value
	for {
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != '(' {
			return Result{}, fmt.Errorf("%w: expected a value list", ErrSyntax)
		}
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return Result{}, err
		}
		raw := splitTopLevel(body)
		vals := make([]Value, len(tab.Columns))
		present := make([]bool, len(vals))
		for k := range vals {
			vals[k] = Null()
		}
		if len(colNames) == 0 {
			if len(raw) != len(tab.Columns) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(raw), len(tab.Columns))
			}
			for k, part := range raw {
				v, e := evalConstExpr(strings.TrimSpace(part))
				if e != nil {
					return Result{}, e
				}
				vals[k] = v
				present[k] = true
			}
		} else {
			if len(raw) != len(colNames) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(raw), len(colNames))
			}
			for k, part := range raw {
				ci := columnIndex(tab, colNames[k])
				if ci < 0 {
					return Result{}, fmt.Errorf("%w: no such column: %s", ErrNoTable, colNames[k])
				}
				v, e := evalConstExpr(strings.TrimSpace(part))
				if e != nil {
					return Result{}, e
				}
				vals[ci] = v
				present[ci] = true
			}
		}
		for k := range vals {
			if !present[k] {
				vals[k] = defaultValue(tab, k)
			}
		}
		batch = append(batch, vals)
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != ',' {
			break
		}
		i++
	}
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	if !isView {
		if err := tx.prepareReturning(tab); err != nil {
			tx.Rollback()
			return Result{}, err
		}
	}
	tx.replace = replace
	var last int64
	affected := int64(0)
	for _, vals := range batch {
		id, err := tx.Insert(name, vals...)
		if err != nil {
			if ignore && errors.Is(err, ErrConstraint) {
				continue
			}
			if upsert != nil && errors.Is(err, ErrConstraint) {
				if err := tx.applyUpsert(tab, vals, upsert); err != nil {
					tx.Rollback()
					return Result{}, err
				}
				if !upsert.doNothing {
					affected++
				}
				continue
			}
			if fail {
				_ = tx.Commit()
				return Result{RowsAffected: affected, LastInsertRowid: last}, err
			}
			tx.Rollback()
			return Result{}, err
		}
		last = id
		affected++
	}
	tx.replace = false
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return Result{RowsAffected: affected, LastInsertRowid: last}, nil
}

func columnIndex(t *Table, name string) int {
	want := foldName(name)
	for i, c := range t.Columns {
		if foldName(c.Name) == want {
			return i
		}
	}
	return -1
}

func scanParen(s string, i int) (string, int, error) {
	if i >= len(s) || s[i] != '(' {
		return "", i, fmt.Errorf("%w: expected (", ErrSyntax)
	}
	start := i + 1
	depth := 1
	i++
	for i < len(s) {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '[':
			for i < len(s) && s[i] != ']' {
				i++
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start:i], i + 1, nil
			}
		}
		i++
	}
	return "", i, fmt.Errorf("%w: unterminated (", ErrSyntax)
}

func parseLiteral(s string) (Value, int, error) {
	if s == "" {
		return Value{}, 0, fmt.Errorf("%w: empty value", ErrSyntax)
	}
	if hasWordAt(s, 0, "NULL") {
		return Null(), 4, nil
	}
	if hasWordAt(s, 0, "TRUE") {
		return Int(1), 4, nil
	}
	if hasWordAt(s, 0, "FALSE") {
		return Int(0), 5, nil
	}
	if s[0] == '\'' {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return Text(b.String()), i + 1, nil
			}
			b.WriteByte(s[i])
		}
		return Value{}, 0, fmt.Errorf("%w: unterminated string", ErrSyntax)
	}
	if (s[0] == 'x' || s[0] == 'X') && len(s) > 2 && s[1] == '\'' {
		j := strings.IndexByte(s[2:], '\'')
		if j < 0 {
			return Value{}, 0, fmt.Errorf("%w: unterminated blob", ErrSyntax)
		}
		raw := s[2 : 2+j]
		b, err := hex.DecodeString(raw)
		if err != nil {
			return Value{}, 0, fmt.Errorf("%w: bad blob", ErrSyntax)
		}
		return Blob(b), 3 + j, nil
	}
	// A numeric literal. Stop at the first byte that cannot belong to a
	// number, so a caller can parse a value list item by item.
	end := 0
	for end < len(s) && (s[end] == '+' || s[end] == '-' || s[end] == '.' || s[end] == 'e' || s[end] == 'E' || s[end] >= '0' && s[end] <= '9') {
		end++
	}
	if end == 0 {
		return Value{}, 0, fmt.Errorf("%w: value %.20q", ErrSyntax, s)
	}
	txt := s[:end]
	if strings.ContainsAny(txt, ".eE") {
		f, err := strconv.ParseFloat(txt, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return Value{}, 0, fmt.Errorf("%w: real %.20q", ErrSyntax, txt)
		}
		// A literal beyond the double range is an infinity, and one below it is
		// zero, which is what the C library stores.
		return Float(f), end, nil
	}
	n, err := strconv.ParseInt(txt, 10, 64)
	if err != nil {
		// An integer too large for int64 becomes a real, as in the C library.
		if f, ferr := strconv.ParseFloat(txt, 64); ferr == nil || errors.Is(ferr, strconv.ErrRange) {
			return Float(f), end, nil
		}
		return Value{}, 0, fmt.Errorf("%w: integer %.20q", ErrSyntax, txt)
	}
	return Int(n), end, nil
}

// Exec runs statements inside an open transaction. It understands the same
// CREATE TABLE and INSERT ... VALUES subset as DB.Exec.
func (t *Tx) Exec(sql string) (Result, error) {
	var res Result
	for _, stmt := range splitStatements(sql) {
		r, err := t.execOne(stmt)
		if err != nil {
			t.db.recordStatement(stmt, r)
			return res, err
		}
		t.db.recordStatement(stmt, r)
		res.RowsAffected += r.RowsAffected
		if r.LastInsertRowid != 0 {
			res.LastInsertRowid = r.LastInsertRowid
		}
	}
	return res, nil
}

// ExecArgs runs Exec after substituting ? placeholders.
func (t *Tx) ExecArgs(sql string, args ...any) (Result, error) {
	// Transaction control on a transaction handle: COMMIT and ROLLBACK end it,
	// savepoints nest inside it, and BEGIN is refused as SQLite refuses it.
	if v := sqlTransactionVerb(sql); v != "" && len(args) == 0 {
		return t.execTransactionVerb(v, sql)
	}
	if paramInsertStatement(t.db, sql, args) {
		if res, ok, err := t.execParamInsert(sql, args); ok || err != nil {
			return res, err
		}
	}
	if paramDMLStatement(t.db, sql, args) {
		if res, ok, err := t.execParamDML(sql, args); ok || err != nil {
			return res, err
		}
	}
	bound, err := bindArgs(sql, args)
	if err != nil {
		return Result{}, err
	}
	return t.Exec(bound)
}

// execTransactionVerb runs one transaction verb against this transaction, which is
// what a statement written inside database/sql or an explicit *Tx needs.
func (t *Tx) execTransactionVerb(verb, stmt string) (Result, error) {
	switch verb {
	case "BEGIN":
		return Result{}, fmt.Errorf("%w: cannot start a transaction within a transaction", ErrBusy)
	case "COMMIT":
		if t.db.sqlTx == t {
			return Result{}, t.db.commitSQLTx()
		}
		return Result{}, t.Commit()
	case "ROLLBACK":
		if t.db.sqlTx == t {
			return Result{}, t.db.rollbackSQLTx()
		}
		return Result{}, t.Rollback()
	case "SAVEPOINT":
		name, _, err := scanName(stmt, skipSpace(stmt, len("SAVEPOINT")))
		if err != nil {
			return Result{}, err
		}
		if err := t.savepoint(name); err != nil {
			return Result{}, err
		}
		for _, atx := range t.db.attachedTxs {
			if err := atx.savepoint(name); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	case "RELEASE":
		name, err := releaseSavepointName(stmt)
		if err != nil {
			return Result{}, err
		}
		if err := t.releaseSavepoint(name); err != nil {
			return Result{}, err
		}
		for _, atx := range t.db.attachedTxs {
			if err := atx.releaseSavepoint(name); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	}
	return Result{}, fmt.Errorf("%w: %s", ErrSyntax, verb)
}

// releaseSavepointName reads the name of a RELEASE [SAVEPOINT] statement.
func releaseSavepointName(stmt string) (string, error) {
	j := skipSpace(skipSQLComments(stmt), len("RELEASE"))
	if hasWordAt(stmt, j, "SAVEPOINT") {
		j = skipSpace(stmt, j+len("SAVEPOINT"))
	}
	name, _, err := scanName(stmt, j)
	return name, err
}

func (t *Tx) execOne(stmt string) (Result, error) {
	if res, ok, err := t.ftsContentlessDMLSQL(stmt); err != nil || ok {
		return res, err
	}
	stmt = skipSQLComments(stmt)
	// ROLLBACK TO <savepoint> is a transaction verb as well; the dispatcher below
	// would otherwise treat it as an unknown statement.
	if v := sqlTransactionVerb(stmt); v == "ROLLBACK" {
		j := skipSpace(stmt, len("ROLLBACK"))
		if hasWordAt(stmt, j, "TO") {
			j = skipSpace(stmt, j+len("TO"))
			if hasWordAt(stmt, j, "SAVEPOINT") {
				j = skipSpace(stmt, j+len("SAVEPOINT"))
			}
			name, _, err := scanName(stmt, j)
			if err != nil {
				return Result{}, err
			}
			return Result{}, t.rollbackToSavepoint(name)
		}
	}
	if v := sqlTransactionVerb(stmt); v != "" {
		return t.execTransactionVerb(v, stmt)
	}
	if stmt == "" {
		return Result{}, nil
	}
	if t.db.queryOnly != 0 && isWriteStatement(stmt) && !isTransactionControl(stmt) {
		return Result{}, ErrReadOnly
	}
	if hasWordAt(stmt, 0, "PRAGMA") {
		return t.execPragma(stmt)
	}
	if tmp, ok := t.db.tempTarget(stmt); ok {
		return tmp.Exec(stmt)
	}
	if isMasterDML(stmt) && t.db.writableSchema != 0 {
		return t.execMasterDML(stmt)
	}
	if res, handled, rerr := t.rtreeNodeDML(stmt); rerr != nil {
		return Result{}, rerr
	} else if handled {
		return res, nil
	}
	if shadow, ok, rerr := t.rtreeDMLTarget(stmt); rerr != nil {
		return Result{}, rerr
	} else if ok {
		return t.execOne(replaceZipTarget(stmt, shadow))
	}
	if res, ok, ferr := t.ftsExplicitInsertSQL(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if res, ok, ferr := t.ftsContentlessInsertSQL(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if res, ok, ferr := t.ftsContentlessDMLSQL(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if res, ok, ferr := t.ftsCommandSQL(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return res, nil
	}
	if ok, derr := t.db.updateDBPage(stmt); derr != nil {
		return Result{}, derr
	} else if ok {
		return Result{RowsAffected: 1}, nil
	}
	if rewritten, ok, ferr := t.ftsDMLTarget(stmt); ferr != nil {
		return Result{}, ferr
	} else if ok {
		return t.execOne(rewritten)
	}
	if name, _, _, ok := zipDMLTarget(stmt); ok {
		if tab := t.tables[foldName(name)]; tab != nil && tab.Virtual && tab.Module == "zipfile" {
			if err := t.backupZipfile(tab); err != nil {
				return Result{}, err
			}
			return t.db.execZipfileDML(stmt, tab)
		}
	}
	if hasWordAt(stmt, 0, "WITH") {
		expanded, err := t.expandCTE(stmt)
		if err != nil {
			return Result{}, err
		}
		if expanded == stmt {
			return Result{}, fmt.Errorf("%w: WITH statement", ErrUnsupported)
		}
		return t.execOne(expanded)
	}
	if dml, _, ok := splitReturning(stmt); ok &&
		(hasWordAt(dml, 0, "INSERT") || hasWordAt(dml, 0, "UPDATE") || hasWordAt(dml, 0, "DELETE")) {
		return t.execOne(dml)
	}
	if hasWordAt(stmt, 0, "CREATE") {
		if hasWordAt(stmt, 0, "CREATE") && hasWordAt(stmt, skipSpace(stmt, len("CREATE")), "VIRTUAL") {
			return Result{}, t.createVirtualTable(stmt)
		}
		if isCreateTableAs(stmt) {
			return Result{}, t.CreateTableAs(stmt)
		}
		if isCreateView(stmt) {
			if _, err := t.CreateView(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if isCreateTrigger(stmt) {
			if _, err := t.CreateTrigger(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if isCreateIndex(stmt) {
			if _, err := t.CreateIndex(stmt); err != nil {
				return Result{}, err
			}
			return Result{}, nil
		}
		if _, err := t.CreateTable(stmt); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	}
	var corr []corrSub
	if hasWordAt(stmt, 0, "INSERT") || hasWordAt(stmt, 0, "UPDATE") || hasWordAt(stmt, 0, "DELETE") {
		allow := !hasWordAt(stmt, 0, "INSERT")
		expanded, err := expandSubqueries(stmt, func(inner string) (*Rows, error) { return t.Query(inner) }, allow, &corr)
		if err != nil {
			return Result{}, err
		}
		stmt = expanded
	}
	if hasWordAt(stmt, 0, "INSERT") {
		return t.execInsert(stmt)
	}
	if hasWordAt(stmt, 0, "UPDATE") {
		return t.execUpdate(stmt, corr)
	}
	if hasWordAt(stmt, 0, "DELETE") {
		return t.execDelete(stmt, corr)
	}
	if hasWordAt(stmt, 0, "ALTER") {
		if isAlterTable(stmt) {
			if isAlterRenameColumn(stmt) {
				return Result{}, t.AlterTableRenameColumn(stmt)
			}
			if isAlterRename(stmt) {
				return Result{}, t.AlterTableRename(stmt)
			}
			if isAlterDropColumn(stmt) {
				return Result{}, t.AlterTableDropColumn(stmt)
			}
			return Result{}, t.AlterTableAddColumn(stmt)
		}
		return Result{}, fmt.Errorf("%w: ALTER statement", ErrUnsupported)
	}
	if hasWordAt(stmt, 0, "ANALYZE") {
		return Result{}, t.Analyze(stmt)
	}
	if hasWordAt(stmt, 0, "REINDEX") {
		return Result{}, t.Reindex(stmt)
	}
	if hasWordAt(stmt, 0, "DROP") {
		switch {
		case isDropView(stmt):
			return Result{}, t.DropView(stmt)
		case isDropTable(stmt):
			return Result{}, t.DropTable(stmt)
		case isDropIndex(stmt):
			return Result{}, t.DropIndex(stmt)
		case isDropTrigger(stmt):
			return Result{}, t.DropTrigger(stmt)
		default:
			return Result{}, fmt.Errorf("%w: DROP statement", ErrUnsupported)
		}
	}
	return Result{}, fmt.Errorf("%w: statement starts with %.20q", ErrSyntax, stmt)
}

func (t *Tx) execInsert(sql string) (Result, error) {
	s := sql
	s, upsert, splitErr := splitInsertUpsert(s)
	if splitErr != nil {
		return Result{}, splitErr
	}
	i := skipSpace(s, 0)
	if !hasWordAt(s, i, "INSERT") {
		return Result{}, fmt.Errorf("%w: expected INSERT", ErrSyntax)
	}
	i = skipSpace(s, i+6)
	ignore := false
	replace := false
	fail := false
	rollback := false
	if hasWordAt(s, i, "OR") {
		i = skipSpace(s, i+2)
		switch {
		case hasWordAt(s, i, "IGNORE"):
			ignore = true
			i = skipSpace(s, i+6)
		case hasWordAt(s, i, "REPLACE"):
			replace = true
			i = skipSpace(s, i+7)
		case hasWordAt(s, i, "ABORT"):
			i = skipSpace(s, i+5)
		case hasWordAt(s, i, "FAIL"):
			fail = true
			i = skipSpace(s, i+4)
		case hasWordAt(s, i, "ROLLBACK"):
			rollback = true
			i = skipSpace(s, i+8)
		default:
			return Result{}, fmt.Errorf("%w: INSERT OR", ErrUnsupported)
		}
	}
	if !hasWordAt(s, i, "INTO") {
		return Result{}, fmt.Errorf("%w: expected INTO", ErrSyntax)
	}
	i = skipSpace(s, i+4)
	name, i, err := scanName(s, i)
	if err != nil {
		return Result{}, err
	}
	tab, ok := t.tables[foldName(name)]
	isView := false
	if !ok {
		v := t.viewLookup(name)
		if v == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrNoTable, name)
		}
		var verr error
		tv, verr := t.db.viewTable(v)
		if verr != nil {
			return Result{}, verr
		}
		tab = tv
		isView = true
	}
	if !isView {
		if err := t.prepareReturning(tab); err != nil {
			return Result{}, err
		}
	}
	i = skipSpace(s, i)
	var colNames []string
	if i < len(s) && s[i] == '(' {
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return Result{}, err
		}
		for _, part := range splitTopLevel(body) {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			n, _, e := scanName(p, 0)
			if e != nil {
				return Result{}, e
			}
			colNames = append(colNames, n)
		}
		i = skipSpace(s, i)
	}
	if hasWordAt(s, i, "DEFAULT") {
		i = skipSpace(s, i+7)
		if !hasWordAt(s, i, "VALUES") {
			return Result{}, fmt.Errorf("%w: expected VALUES after DEFAULT", ErrSyntax)
		}
		vals := make([]Value, len(tab.Columns))
		for k := range vals {
			vals[k] = defaultValue(tab, k)
		}
		id, err := t.Insert(name, vals...)
		if err != nil {
			return Result{}, err
		}
		return Result{RowsAffected: 1, LastInsertRowid: id}, nil
	}
	if hasWordAt(s, i, "SELECT") || hasWordAt(s, i, "WITH") {
		return t.execInsertSelect(name, tab, colNames, s[i:], ignore, upsert)
	}
	if !hasWordAt(s, i, "VALUES") {
		return Result{}, fmt.Errorf("%w: INSERT requires VALUES or SELECT", ErrUnsupported)
	}
	i = skipSpace(s, i+6)
	var total int64
	var last int64
	for {
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != '(' {
			return Result{}, fmt.Errorf("%w: expected a value list", ErrSyntax)
		}
		var body string
		body, i, err = scanParen(s, i)
		if err != nil {
			return Result{}, err
		}
		raw := splitTopLevel(body)
		vals := make([]Value, len(tab.Columns))
		present := make([]bool, len(vals))
		for k := range vals {
			vals[k] = Null()
		}
		if len(colNames) == 0 {
			if len(raw) != len(tab.Columns) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(raw), len(tab.Columns))
			}
			for k, part := range raw {
				v, e := evalConstExpr(strings.TrimSpace(part))
				if e != nil {
					return Result{}, e
				}
				vals[k] = v
				present[k] = true
			}
		} else {
			if len(raw) != len(colNames) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(raw), len(colNames))
			}
			for k, part := range raw {
				ci := columnIndex(tab, colNames[k])
				if ci < 0 {
					return Result{}, fmt.Errorf("%w: no such column: %s", ErrNoTable, colNames[k])
				}
				v, e := evalConstExpr(strings.TrimSpace(part))
				if e != nil {
					return Result{}, e
				}
				vals[ci] = v
				present[ci] = true
			}
		}
		for k := range vals {
			if !present[k] {
				vals[k] = defaultValue(tab, k)
			}
		}
		t.replace = replace
		id, e := t.Insert(name, vals...)
		t.replace = false
		if e != nil {
			if upsert != nil && !ignore && errors.Is(e, ErrConstraint) {
				if err := t.applyUpsert(tab, vals, upsert); err != nil {
					return Result{}, err
				}
				if !upsert.doNothing {
					total++
				}
				i = skipSpace(s, i)
				if i < len(s) && s[i] == ',' {
					i++
					continue
				}
				break
			}
			if ignore && errors.Is(e, ErrConstraint) {
				i = skipSpace(s, i)
				if i < len(s) && s[i] == ',' {
					i++
					continue
				}
				break
			}
			if rollback {
				_ = t.Rollback()
				return Result{}, e
			}
			if fail {
				return Result{RowsAffected: total, LastInsertRowid: last}, e
			}
			return Result{}, e
		}
		total++
		last = id
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != ',' {
			break
		}
		i++
	}
	return Result{RowsAffected: total, LastInsertRowid: last}, nil
}

func isCreateIndex(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return false
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "UNIQUE") {
		i = skipSpace(sql, i+6)
	}
	return hasWordAt(sql, i, "INDEX")
}

func isCreateTrigger(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return false
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "TEMP") || hasWordAt(sql, i, "TEMPORARY") {
		return false
	}
	return hasWordAt(sql, i, "TRIGGER")
}

func evalConstExpr(s string) (Value, error) {
	e, err := parseExprText(s)
	if err != nil {
		return Value{}, err
	}
	return e.eval(0, nil)
}

func isCreateView(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return false
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "TEMP") || hasWordAt(sql, i, "TEMPORARY") {
		i = skipSpace(sql, i+6)
	}
	return hasWordAt(sql, i, "VIEW")
}

func isDropView(sql string) bool {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "DROP") {
		return false
	}
	i = skipSpace(sql, i+4)
	return hasWordAt(sql, i, "VIEW")
}

func (db *DB) execInsertSelect(name string, tab *Table, cols []string, source string, ignore bool, upsert *upsertSpec) (Result, error) {
	tx, err := db.Begin()
	if err != nil {
		return Result{}, err
	}
	res, err := tx.execInsertSelect(name, tab, cols, source, ignore, upsert)
	if err != nil {
		tx.Rollback()
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func (t *Tx) execInsertSelect(name string, tab *Table, cols []string, source string, ignore bool, upsert *upsertSpec) (Result, error) {
	r, err := t.Query(source)
	if err != nil {
		return Result{}, err
	}
	var rows [][]Value
	for r.Next() {
		rows = append(rows, append([]Value(nil), r.Values()...))
	}
	if err := r.Err(); err != nil {
		r.Close()
		return Result{}, err
	}
	r.Close()
	var last int64
	affected := int64(0)
	for _, src := range rows {
		vals := make([]Value, len(tab.Columns))
		present := make([]bool, len(vals))
		for i := range vals {
			vals[i] = Null()
		}
		if len(cols) == 0 {
			if len(src) > len(vals) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(src), len(vals))
			}
			copy(vals, src)
			for i := range src {
				present[i] = true
			}
		} else {
			if len(src) != len(cols) {
				return Result{}, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(src), len(cols))
			}
			for i, c := range cols {
				ci := columnIndex(tab, c)
				if ci < 0 {
					return Result{}, fmt.Errorf("%w: no such column: %s", ErrNoTable, c)
				}
				vals[ci] = src[i]
				present[ci] = true
			}
		}
		for i := range vals {
			if !present[i] {
				vals[i] = defaultValue(tab, i)
			}
		}
		id, err := t.Insert(name, vals...)
		if err != nil {
			if ignore && errors.Is(err, ErrConstraint) {
				continue
			}
			if upsert != nil && errors.Is(err, ErrConstraint) {
				if err := t.applyUpsert(tab, vals, upsert); err != nil {
					return Result{}, err
				}
				if !upsert.doNothing {
					affected++
				}
				continue
			}
			return Result{}, err
		}
		last = id
		affected++
	}
	return Result{RowsAffected: affected, LastInsertRowid: last}, nil
}

func (db *DB) execInsertDefault(name string, tab *Table) (Result, error) {
	vals := make([]Value, len(tab.Columns))
	for i := range vals {
		vals[i] = defaultValue(tab, i)
	}
	id, err := db.Insert(name, vals...)
	if err != nil {
		return Result{}, err
	}
	return Result{RowsAffected: 1, LastInsertRowid: id}, nil
}

func (db *DB) recordStatement(stmt string, r Result) {
	s := strings.TrimSpace(stmt)
	if !(hasWordAt(s, 0, "INSERT") || hasWordAt(s, 0, "UPDATE") || hasWordAt(s, 0, "DELETE") || hasWordAt(s, 0, "REPLACE")) {
		return
	}
	db.changes = r.RowsAffected
	db.totalChanges += r.RowsAffected
	if r.LastInsertRowid != 0 {
		db.lastRowid = r.LastInsertRowid
	}
}
