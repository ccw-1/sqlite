package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpsert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upsert.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, b TEXT UNIQUE, n INT DEFAULT 0); INSERT INTO t VALUES (1,'one',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'ONE',5) ON CONFLICT DO UPDATE SET b=excluded.b, n=excluded.n"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (2,'ONE',7) ON CONFLICT(b) DO UPDATE SET n=excluded.n"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'ignored',9) ON CONFLICT DO NOTHING"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (3,'three',3) ON CONFLICT DO UPDATE SET n=excluded.n WHERE excluded.n > 0"); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT id,b,n FROM t ORDER BY id;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1|ONE|7") || !strings.Contains(out, "3|three|3") || strings.Contains(out, "2|") {
		t.Fatalf("upsert:\n%s", out)
	}
}
