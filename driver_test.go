package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ccw-1/sqlite"
)

func TestDriverBasic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "driver.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)"); err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec("INSERT INTO t VALUES (?,?,?)", 1, "one", 1.5)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil || id != 1 {
		t.Fatalf("last id %d err %v", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		t.Fatalf("affected %d err %v", n, err)
	}
	var a int64
	var b string
	var c float64
	if err := db.QueryRow("SELECT a,b,c FROM t WHERE a = ?", 1).Scan(&a, &b, &c); err != nil {
		t.Fatal(err)
	}
	if a != 1 || b != "one" || c != 1.5 {
		t.Fatalf("row %d %q %f", a, b, c)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	cols, err := rows.Columns()
	if err != nil || len(cols) != 2 || cols[0] != "a" {
		t.Fatalf("columns %v err %v", cols, err)
	}
	rows.Close()
	if _, err := db.Exec("UPDATE t SET b = ? WHERE a = ?", "changed", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a = ?", 1); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("count after delete %d", remaining)
	}
}

func TestDriverTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tx.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES (?,?)", 1, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE t SET b = ?", "y"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rollback left %d rows", n)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES (?,?)", 2, "y"); err != nil {
		t.Fatal(err)
	}
	var inside int
	if err := tx.QueryRow("SELECT count(*) FROM t").Scan(&inside); err != nil {
		t.Fatal(err)
	}
	if inside != 1 {
		t.Fatalf("transaction saw %d rows", inside)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("commit left %d rows", n)
	}
}

func TestDriverPreparedAndMemory(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	stmt, err := db.Prepare("INSERT INTO t VALUES (?,?)")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 0; i < 3; i++ {
		if _, err := stmt.Exec(i+1, "v"); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("count %d", n)
	}
}

func TestDriverColumnTypesAndConnector(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER, b TEXT, c REAL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (?,?,?)", 1, "x", 1.5); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b,c FROM t")
	if err != nil {
		t.Fatal(err)
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		t.Fatal(err)
	}
	wantTypes := []string{"INTEGER", "TEXT", "REAL"}
	wantScan := []reflect.Type{reflect.TypeOf(int64(0)), reflect.TypeOf(""), reflect.TypeOf(float64(0))}
	for i, ct := range types {
		if ct.DatabaseTypeName() != wantTypes[i] {
			t.Errorf("column %d type %q, want %q", i, ct.DatabaseTypeName(), wantTypes[i])
		}
		if ct.ScanType() != wantScan[i] {
			t.Errorf("column %d scan %v, want %v", i, ct.ScanType(), wantScan[i])
		}
		if nullable, ok := ct.Nullable(); !ok || !nullable {
			t.Errorf("column %d nullable %v %v", i, nullable, ok)
		}
	}
	rows.Close()

	d := &sqlite.Driver{}
	conn, err := d.OpenConnector(path)
	if err != nil {
		t.Fatal(err)
	}
	db2 := sql.OpenDB(conn)
	if _, err := db2.Exec("INSERT INTO t VALUES (2,'y',2.5)"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db2.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("connector count %d", n)
	}
	db2.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := db.QueryContext(ctx, "SELECT * FROM t"); err == nil {
		t.Fatal("cancelled query succeeded")
	}
}

func TestDriverContextAndTxOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctxapi.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := db.PrepareContext(ctx, "INSERT INTO t VALUES (?)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecContext(ctx, 7); err != nil {
		t.Fatal(err)
	}
	st.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO t VALUES (?)", 8); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}); err == nil {
		t.Fatal("unsupported isolation level accepted")
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("count %d", n)
	}
}
