package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWithoutRowidTriggers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wrt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := `CREATE TABLE t(a INT PRIMARY KEY, b INT) WITHOUT ROWID;
CREATE TABLE log(op TEXT, a INT, b INT);
CREATE TRIGGER ti AFTER INSERT ON t BEGIN INSERT INTO log VALUES ('i',new.a,new.b); END;
CREATE TRIGGER tu AFTER UPDATE ON t BEGIN INSERT INTO log VALUES ('u',new.a,new.b); END;
CREATE TRIGGER td AFTER DELETE ON t BEGIN INSERT INTO log VALUES ('d',old.a,old.b); END;
INSERT INTO t VALUES (1,10),(2,20);
UPDATE t SET b=11 WHERE a=1;
UPDATE t SET a=3 WHERE a=2;
DELETE FROM t WHERE a=3;`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT a,b FROM t ORDER BY a", "SELECT op,a,b FROM log ORDER BY rowid"} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
