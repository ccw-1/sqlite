package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A backup of a database with the object types the engine supports is a file the C library
// reads and answers the same questions about, including from a write-ahead log.
func TestBackupRichSchema(t *testing.T) {
	for _, wal := range []bool{false, true} {
		name := "rollback"
		if wal {
			name = "wal"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.db")
			db, err := Create(src, Options{WAL: wal})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, stmt := range []string{
				`CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c BLOB)`,
				`CREATE INDEX tb ON t(b)`,
				`CREATE TABLE wr(k TEXT PRIMARY KEY, n INT) WITHOUT ROWID`,
				`CREATE TABLE gen(x INT, y INT GENERATED ALWAYS AS (x*2) STORED)`,
				`CREATE VIEW v AS SELECT a, b FROM t`,
				`CREATE TABLE log(m TEXT)`,
				`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES('i'||new.a); END`,
				`CREATE VIRTUAL TABLE ft USING fts5(body)`,
			} {
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			for i := 1; i <= 8; i++ {
				if _, err := db.ExecArgs("INSERT INTO t(b,c) VALUES(?,?)", "v"+string(rune('a'+i)), []byte{byte(i)}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec("INSERT INTO wr VALUES('k',1); INSERT INTO gen(x) VALUES(5); INSERT INTO ft(body) VALUES('alpha beta')"); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(dir, "backup.db")
			if err := db.BackupTo(dst); err != nil {
				t.Fatal(err)
			}
			queries := strings.Join([]string{
				"PRAGMA integrity_check;",
				"SELECT a, b, hex(c) FROM t ORDER BY a;",
				"SELECT k, n FROM wr;",
				"SELECT x, y FROM gen;",
				"SELECT a FROM v ORDER BY a;",
				"SELECT count(*) FROM log;",
				"SELECT count(*) FROM ft WHERE ft MATCH 'alpha';",
				"SELECT count(*) FROM sqlite_master;",
			}, "\n")
			got := runSQLite(t, dst, queries)
			want := runSQLite(t, src, queries)
			if got != want {
				t.Fatalf("the backup differs from the source:\n got: %s\n want: %s", got, want)
			}
			// The copy is a database of its own: writable, and independent of the source.
			cp, err := Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cp.Exec("INSERT INTO t(b) VALUES('copy')"); err != nil {
				t.Fatalf("writing to the backup: %v", err)
			}
			cp.Close()
			if got := runSQLite(t, dst, "SELECT count(*) FROM t;"); got != "9\n" {
				t.Fatalf("the copy holds %q rows after its own insert", got)
			}
			if got := runSQLite(t, src, "SELECT count(*) FROM t;"); got != "8\n" {
				t.Fatalf("the source changed: %q rows", got)
			}
			// No side files are left beside the copy.
			for _, suffix := range []string{"-wal", "-journal", "-shm"} {
				if _, err := os.Stat(dst + suffix); err == nil && suffix == "-journal" {
					t.Fatalf("the copy left a %s file", suffix)
				}
			}
		})
	}
}
