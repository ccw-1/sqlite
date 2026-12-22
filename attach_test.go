package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachReadOnly(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	mainDB, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mainDB.Close()
	if _, err := mainDB.Exec("CREATE TABLE t(a INT, b TEXT); INSERT INTO t VALUES (1,'one'),(2,'two')"); err != nil {
		t.Fatal(err)
	}
	auxDB, err := Create(auxPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auxDB.Exec("CREATE TABLE u(id INT, v TEXT); INSERT INTO u VALUES (1,'x'),(3,'z')"); err != nil {
		t.Fatal(err)
	}
	auxDB.Close()
	if _, err := mainDB.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"SELECT id, v FROM aux.u ORDER BY id",
		"SELECT count(*) FROM aux.u",
		"SELECT t.a, u.v FROM t JOIN aux.u AS u ON u.id = t.a ORDER BY t.a",
		"SELECT t.b FROM t, aux.u AS u WHERE u.id = t.a ORDER BY t.b",
		"SELECT max(id) FROM aux.u",
	}
	for _, q := range queries {
		rows, err := mainDB.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, mainPath, "ATTACH '"+auxPath+"' AS aux; "+q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
	if _, err := mainDB.Exec("ATTACH '" + auxPath + "' AS aux"); err == nil {
		t.Fatal("duplicate ATTACH accepted")
	}
	if _, err := mainDB.Exec("DETACH aux"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Query("SELECT * FROM aux.u"); err == nil {
		t.Fatal("detached database still queryable")
	}
	if _, err := mainDB.Exec("DETACH nope"); err == nil {
		t.Fatal("DETACH of missing database accepted")
	}
	missingPath := filepath.Join(dir, "missing.db")
	if _, err := mainDB.Exec("ATTACH '" + missingPath + "' AS m"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("CREATE TABLE m.x(a INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Query("SELECT * FROM m.x"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("DETACH m"); err != nil {
		t.Fatal(err)
	}
}

func TestAttachedSchemaMetadata(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "mainam.db")
	auxPath := filepath.Join(dir, "auxam.db")
	setup := "ATTACH '" + auxPath + "' AS ax; " +
		"CREATE TABLE ax.t(a INT, b TEXT); CREATE INDEX ax.i ON t(a); " +
		"CREATE TABLE m(a INT);"
	runSQLite(t, mainPath, setup)
	_ = prepareDBFile(auxPath)
	db, err := Open(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("ATTACH '" + auxPath + "' AS ax"); err != nil {
		t.Fatal(err)
	}
	attachOnly := "ATTACH '" + auxPath + "' AS ax; "
	queries := []string{
		"PRAGMA ax.table_info(t)",
		"PRAGMA ax.index_list(t)",
		"PRAGMA ax.table_list",
		"SELECT schema,name,type FROM pragma_table_list WHERE schema='ax' ORDER BY name",
		"PRAGMA main.table_info(m)",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, mainPath, attachOnly+q+";"))
		if strings.HasPrefix(q, "PRAGMA ax.table_list") {
			got, want = sortedLines(got), sortedLines(want)
		}
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}

func TestAttachedWrites(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "mainw.db")
	auxPath := filepath.Join(dir, "auxw.db")
	mainDB, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mainDB.Close()
	if _, err := mainDB.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	auxDB, err := Create(auxPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auxDB.Exec("CREATE TABLE u(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO u VALUES (1,'a')"); err != nil {
		t.Fatal(err)
	}
	auxDB.Close()
	if _, err := mainDB.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("INSERT INTO aux.u VALUES (2,'b')"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("UPDATE aux.u SET v='c' WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("DELETE FROM aux.u WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("INSERT INTO main.t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("INSERT INTO aux.u VALUES (3,'d')"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("DETACH aux"); err != nil {
		t.Fatal(err)
	}
	check, err := Open(auxPath)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	rows, err := check.Query("SELECT id, v FROM u ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2|c" {
		t.Fatalf("attached rows: %q", got)
	}
}

func TestAttachedDDL(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "maind.db")
	auxPath := filepath.Join(dir, "auxd.db")
	mainDB, err := Create(mainPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mainDB.Close()
	auxDB, err := Create(auxPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	auxDB.Close()
	if _, err := mainDB.Exec("ATTACH '" + auxPath + "' AS aux"); err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		"CREATE TABLE aux.u(id INTEGER PRIMARY KEY, v TEXT)",
		"CREATE INDEX aux.iu ON u(v)",
		"CREATE TABLE aux.log(x TEXT)",
		"CREATE TRIGGER aux.tr AFTER INSERT ON u BEGIN INSERT INTO log VALUES(new.v); END",
		"CREATE VIEW aux.v AS SELECT v FROM u",
		"INSERT INTO aux.u VALUES (1,'a')",
		"ALTER TABLE aux.u ADD COLUMN n INT DEFAULT 0",
		"ANALYZE aux.u",
		"REINDEX aux.iu",
	}
	for _, stmt := range stmts {
		if _, err := mainDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, q := range []string{
		"SELECT id, v, n FROM aux.u",
		"SELECT x FROM aux.log",
		"SELECT * FROM aux.v",
	} {
		rows, err := mainDB.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got == "" {
			t.Errorf("%s returned no rows", q)
		}
	}
	if _, err := mainDB.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("CREATE TABLE aux.blocked(x INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if _, err := mainDB.Query("SELECT * FROM aux.blocked"); err == nil {
		t.Fatal("attached DDL survived ROLLBACK")
	}
	for _, stmt := range []string{"DROP VIEW aux.v", "DROP TRIGGER aux.tr", "DROP INDEX aux.iu", "DROP TABLE aux.log", "DROP TABLE aux.u"} {
		if _, err := mainDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := mainDB.Query("SELECT * FROM aux.u"); err == nil {
		t.Fatal("dropped attached table still queryable")
	}
}
