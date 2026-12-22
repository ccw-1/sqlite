package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateIfNotExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ifne.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT, b INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS ib ON t(b)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS ib ON t(b)"); err != nil {
		t.Fatalf("second IF NOT EXISTS index: %v", err)
	}
	if _, err := db.Exec("CREATE INDEX ib ON t(b)"); err == nil {
		t.Fatal("plain duplicate index accepted")
	}
	if _, err := db.Exec("CREATE VIEW IF NOT EXISTS v AS SELECT a FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIEW IF NOT EXISTS v AS SELECT b FROM t"); err != nil {
		t.Fatalf("second IF NOT EXISTS view: %v", err)
	}
	if _, err := db.Exec("CREATE TRIGGER IF NOT EXISTS tr AFTER INSERT ON t BEGIN SELECT 1; END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER IF NOT EXISTS tr AFTER INSERT ON t BEGIN SELECT 2; END"); err != nil {
		t.Fatalf("second IF NOT EXISTS trigger: %v", err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM sqlite_master WHERE name IN ('ib','v','tr');")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "3") {
		t.Fatalf("if not exists:\n%s", out)
	}
}
