package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyAlterTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := `CREATE TABLE p(a PRIMARY KEY); CREATE TABLE c(x REFERENCES p(a)); CREATE TABLE log(a);
CREATE VIEW v AS SELECT * FROM p;
CREATE TRIGGER tr AFTER INSERT ON p BEGIN INSERT INTO log SELECT a FROM p; END;
PRAGMA legacy_alter_table=ON;
ALTER TABLE p RENAME TO q;`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT name, sql FROM sqlite_master ORDER BY name"} {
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
