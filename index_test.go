package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateAndMaintainIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idx.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER); INSERT INTO t VALUES (1,'one',10),(2,'two',20),(3,'three',30);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	// Inserts after the index exists are maintained incrementally.
	if _, err := db.Exec("INSERT INTO t VALUES (4,'four',40),(5,'five',50);"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT b FROM t WHERE b='four'; SELECT count(*) FROM t INDEXED BY ib WHERE b>'';")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "four") || !strings.Contains(out, "5") {
		t.Fatalf("insert:\n%s", out)
	}
	// Updates and deletes rebuild the index at commit.
	if _, err := db.Exec("UPDATE t SET b='FOUR' WHERE a=4; DELETE FROM t WHERE a=2;"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT b FROM t WHERE b='FOUR'; SELECT count(*) FROM t INDEXED BY ib;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "FOUR") || !strings.Contains(out, "4") {
		t.Fatalf("update/delete:\n%s", out)
	}
	// Create an index over existing rows.
	if _, err := db.Exec("CREATE INDEX ic ON t(c)"); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY ic WHERE c>=20;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("create over rows:\n%s", out)
	}
}

func TestWriteExistingSQLiteIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<200)
  INSERT INTO t SELECT x, 'v'||x, x*2 FROM n;
CREATE INDEX ib ON t(b);
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(201), Text("new"), Int(402)); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete("t", 100); err != nil {
		t.Fatal(err)
	}
	if err := db.Update("t", 101, Int(101), Text("updated"), Int(202)); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT b FROM t WHERE b='new'; SELECT b FROM t WHERE b='updated'; SELECT count(*) FROM t INDEXED BY ib;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "new") || !strings.Contains(out, "updated") {
		t.Fatalf("existing index:\n%s", out)
	}
}

func TestUnsupportedIndexBlocksWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uniq.db")
	runSQLite(t, path, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE); INSERT INTO t VALUES(1,'x');")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(2), Text("y")); err != nil {
		t.Fatalf("insert into a table with a UNIQUE index: %v", err)
	}
	if _, err := db.Insert("t", Int(3), Text("x")); err == nil {
		t.Fatal("duplicate UNIQUE value accepted")
	}
}

func TestIndexSplitsAndOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bigidx.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4000; i++ {
		body := strings.Repeat(string(rune('a'+i%26)), 20+(i%300))
		if err := tx.InsertRowid("t", int64(i), Null(), Text(body), Int(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	// A wide indexed value spills the index payload to overflow pages.
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 4001; i <= 4200; i++ {
		if err := tx.InsertRowid("t", int64(i), Null(), Text("WIDE"+strings.Repeat("Z", 2996)), Int(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*),min(a),max(a) FROM t; SELECT count(*) FROM t WHERE b LIKE 'WIDE%'; SELECT count(*) FROM t INDEXED BY ib WHERE b LIKE 'WIDE%'; SELECT count(*) FROM t INDEXED BY ib WHERE c > 3900;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "200") || !strings.Contains(out, "300") {
		t.Fatalf("index splits:\n%s", out)
	}
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1000; i <= 3000; i += 2 {
		if err := tx.Delete("t", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out = runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t INDEXED BY ib;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3199") {
		t.Fatalf("index rebuild:\n%s", out)
	}
}
