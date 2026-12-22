package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithoutRowidSecondaryIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wri.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INT PRIMARY KEY, b INT, c TEXT) WITHOUT ROWID; CREATE INDEX ib ON t(b); CREATE UNIQUE INDEX ibc ON t(b,c)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,20,'x'),(2,10,'y'),(3,20,'z')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	q := "PRAGMA integrity_check; SELECT a,b,c FROM t ORDER BY a; SELECT a FROM t INDEXED BY ib WHERE b=20 ORDER BY a"
	out := strings.TrimSpace(runSQLite(t, path, q+";"))
	if !strings.HasPrefix(out, "ok") {
		t.Fatalf("integrity after create/insert:\n%s", out)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET b=30 WHERE a=2; DELETE FROM t WHERE a=1; INSERT INTO t VALUES (4,40,'w')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out = strings.TrimSpace(runSQLite(t, path, q+";"))
	if !strings.HasPrefix(out, "ok") || !strings.Contains(out, "4|40|w") {
		t.Fatalf("integrity after writes:\n%s", out)
	}
}
