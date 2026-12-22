package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestTriggersInsertUpdateDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trig.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sql := `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
CREATE TABLE log(op TEXT, id INTEGER, oldb TEXT, newb TEXT);
CREATE TRIGGER ti AFTER INSERT ON t BEGIN INSERT INTO log VALUES ('I', NEW.a, OLD.b, NEW.b); END;
CREATE TRIGGER tu AFTER UPDATE ON t BEGIN INSERT INTO log VALUES ('U', NEW.a, OLD.b, NEW.b); END;
CREATE TRIGGER td BEFORE DELETE ON t BEGIN INSERT INTO log VALUES ('D', OLD.a, OLD.b, NEW.b); END;
`
	if _, err := db.Exec(sql); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'one',10),(2,'two',20);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET b='ONE' WHERE a=1;"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE a=2;"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT op,id,oldb,newb FROM log ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 4 {
		t.Fatalf("log rows %d: %#v", len(got), got)
	}
	if got[0][0].Text(EncUTF8) != "I" || got[0][2].Kind != KindNull || got[0][3].Text(EncUTF8) != "one" {
		t.Fatalf("insert trigger: %#v", got[0])
	}
	if got[2][0].Text(EncUTF8) != "U" || got[2][2].Text(EncUTF8) != "one" || got[2][3].Text(EncUTF8) != "ONE" {
		t.Fatalf("update trigger: %#v", got[2])
	}
	if got[3][0].Text(EncUTF8) != "D" || got[3][2].Text(EncUTF8) != "two" {
		t.Fatalf("delete trigger: %#v", got[3])
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT count(*) FROM t; SELECT count(*) FROM log;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1\n4") {
		t.Fatalf("sqlite:\n%s", out)
	}
}

func TestTriggerWhenAndUpdateOf(t *testing.T) {
	path := filepath.Join(t.TempDir(), "when.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INTEGER);
CREATE TABLE log(x TEXT);
CREATE TRIGGER only_b AFTER UPDATE OF b ON t WHEN NEW.b <> OLD.b BEGIN INSERT INTO log VALUES (NEW.b); END;
CREATE TRIGGER positive AFTER INSERT ON t WHEN NEW.c > 0 BEGIN INSERT INTO log VALUES ('pos'); END;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1,'a',0),(2,'b',5);"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE t SET c=9 WHERE a=1; UPDATE t SET b='B' WHERE a=2;"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT x FROM log ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	got := collect(t, rows)
	if len(got) != 2 || got[0][0].Text(EncUTF8) != "pos" || got[1][0].Text(EncUTF8) != "B" {
		t.Fatalf("log: %#v", got)
	}
}

func TestExistingTriggerAndBodyUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existingtrigger.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TABLE total(n INTEGER);
INSERT INTO total VALUES (0);
CREATE TRIGGER bump AFTER INSERT ON t BEGIN UPDATE total SET n = n + 1; END;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(1), Text("x")); err != nil {
		t.Fatal(err)
	}
	out := runSQLite(t, path, "PRAGMA integrity_check; SELECT n FROM total;")
	if !strings.Contains(out, "ok") || !strings.Contains(out, "1") {
		t.Fatalf("trigger body update:\n%s", out)
	}
}

func TestUnsupportedTriggerBlocksWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "badtrigger.db")
	runSQLite(t, path, `
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TRIGGER ti AFTER INSERT ON t BEGIN WITH c AS (SELECT 1) SELECT * FROM c; END;
`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Insert("t", Int(1), Text("x")); err == nil {
		t.Fatal("a table with an unsupported trigger should block writes")
	}
}

func TestRaiseAbortAndIgnore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raise.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TABLE log(x TEXT);
CREATE TRIGGER no_two BEFORE INSERT ON t WHEN NEW.a=2 BEGIN SELECT RAISE(ABORT,'no two'); END;
CREATE TRIGGER skip_three BEFORE INSERT ON t WHEN NEW.a=3 BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER body_select AFTER INSERT ON t BEGIN SELECT lower(NEW.b) FROM t LIMIT 1; END;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(2), Text("two")); !errors.Is(err, ErrConstraint) {
		t.Fatalf("RAISE(ABORT): %v", err)
	}
	if _, err := db.Insert("t", Int(3), Text("three")); err != nil {
		t.Fatalf("RAISE(IGNORE): %v", err)
	}
	if _, err := db.Insert("t", Int(1), Text("ONE")); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a,b FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if strings.TrimSpace(got) != "1|ONE" {
		t.Fatalf("rows after RAISE: %q", got)
	}
}

func TestRecursiveTriggers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recursive.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);
CREATE TRIGGER chain AFTER INSERT ON t WHEN NEW.a<3 BEGIN INSERT INTO t VALUES (NEW.a+1,'x'); END;
`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(1), Text("x")); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT count(*),max(a) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := rowsText(collect(t, rows))
	if strings.TrimSpace(got) != "2|2" {
		t.Fatalf("recursive off: %q", got)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	db.SetRecursiveTriggers(true)
	if _, err := db.Insert("t", Int(1), Text("x")); err != nil {
		t.Fatal(err)
	}
	rows, err = db.Query("SELECT count(*),max(a) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got = rowsText(collect(t, rows))
	if strings.TrimSpace(got) != "3|3" {
		t.Fatalf("recursive on: %q", got)
	}
}
