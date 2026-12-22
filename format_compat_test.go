package sqlite

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The binary compatibility contract: a file this engine writes is read by the C
// library, and a file the C library writes is read by this engine, for every
// kind of object the engine can create.
//
// Each case builds two files from the same statements, one with each engine, and
// then answers the same probes four ways:
//
//	our engine on our file, the C library on our file   (write compatibility)
//	our engine on the C file, the C library on the C file (read compatibility)
type formatCase struct {
	name     string
	setup    string
	probes   []string
	pageSize int
}

func formatCases() []formatCase {
	return []formatCase{
		{
			name: "column types and constraints",
			setup: `CREATE TABLE t(
				id INTEGER PRIMARY KEY,
				i INT NOT NULL,
				r REAL,
				x TEXT DEFAULT 'dflt',
				b BLOB,
				u TEXT UNIQUE,
				c INT CHECK (c > 0),
				s ANY
			);
			INSERT INTO t VALUES(1, 7, 1.5, 'one', X'00FF', 'a', 3, 'text');
			INSERT INTO t VALUES(2, -3, -0.25, NULL, NULL, 'b', 1, 42);
			INSERT INTO t (i, u, c) VALUES (9, 'c', 2);
			CREATE TABLE s(a INT, b TEXT, c REAL) STRICT;
			INSERT INTO s VALUES(1, 'x', 0.5);`,
			probes: []string{
				"SELECT id, i, printf('%.2f', r), quote(x), quote(b), u, c, typeof(s) FROM t ORDER BY id",
				"SELECT count(*), sum(i), printf('%.2f', sum(r)) FROM t",
				"SELECT a, b, printf('%.1f', c) FROM s",
				"SELECT name FROM sqlite_master WHERE type='table' ORDER BY name",
			},
		},
		{
			name: "indexes",
			setup: `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b TEXT, c TEXT);
			CREATE INDEX i_a ON t(a);
			CREATE UNIQUE INDEX i_b ON t(b COLLATE NOCASE);
			CREATE INDEX i_p ON t(c) WHERE a > 0;
			CREATE INDEX i_e ON t(abs(a));
			CREATE INDEX i_d ON t(a DESC, b);
			INSERT INTO t VALUES(1, 10, 'Alpha', 'x');
			INSERT INTO t VALUES(2, -4, 'beta', 'y');
			INSERT INTO t VALUES(3, 0, 'GAMMA', 'x');
			INSERT INTO t VALUES(4, 10, 'delta', NULL);
			CREATE TABLE w(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID;
			INSERT INTO w VALUES('a', 1), ('b', 2), ('c', 3);
			CREATE INDEX w_v ON w(v);`,
			probes: []string{
				"SELECT id FROM t WHERE a = 10 ORDER BY id",
				"SELECT id FROM t WHERE b = 'alpha'",
				"SELECT id FROM t WHERE a > 0 ORDER BY id",
				"SELECT id FROM t WHERE abs(a) = 4",
				"SELECT id FROM t ORDER BY a DESC, b LIMIT 3",
				"SELECT k, v FROM w ORDER BY k",
				"SELECT k FROM w WHERE v > 1 ORDER BY k",
				"SELECT count(*) FROM t WHERE c = 'x'",
			},
		},
		{
			name: "triggers views and generated columns",
			setup: `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, g INT GENERATED ALWAYS AS (a * 2) VIRTUAL,
				st TEXT GENERATED ALWAYS AS (a + 100) STORED);
			CREATE TABLE audit(id INTEGER PRIMARY KEY, what TEXT, val INT);
			CREATE TRIGGER tr_ai AFTER INSERT ON t BEGIN
				INSERT INTO audit(what, val) VALUES('ins', NEW.a);
			END;
			CREATE TRIGGER tr_au AFTER UPDATE OF a ON t WHEN NEW.a <> OLD.a BEGIN
				INSERT INTO audit(what, val) VALUES('upd', NEW.a);
			END;
			CREATE VIEW v AS SELECT id, a, g, st FROM t WHERE a >= 0;
			INSERT INTO t(id, a) VALUES(1, 5), (2, -1);
			UPDATE t SET a = 7 WHERE id = 1;`,
			probes: []string{
				"SELECT id, a, g, st FROM t ORDER BY id",
				"SELECT id, what, val FROM audit ORDER BY id",
				"SELECT id, a FROM v ORDER BY id",
				"SELECT count(*) FROM sqlite_master WHERE type = 'trigger'",
			},
		},
		{
			name: "full text default",
			setup: `CREATE VIRTUAL TABLE ft USING fts5(title, body);
			INSERT INTO ft VALUES('one','the quick brown fox'),('two','lazy dog'),
				('three','quick brown dogs and a fox'),('four','nothing here');
			CREATE VIRTUAL TABLE tri USING fts5(body, tokenize='trigram');
			INSERT INTO tri VALUES('alpha beta'),('gamma delta');
			CREATE VIRTUAL TABLE por USING fts5(body, tokenize='porter');
			INSERT INTO por VALUES('running runs runner'),('walking walks');`,
			probes: []string{
				"SELECT rowid FROM ft WHERE ft MATCH 'quick' ORDER BY rowid",
				"SELECT rowid FROM ft WHERE ft MATCH '\"quick brown\"' ORDER BY rowid",
				"SELECT count(*) FROM ft WHERE ft MATCH 'quick OR fox'",
				"SELECT count(*) FROM ft WHERE ft MATCH 'title:two'",
				"SELECT rowid FROM ft WHERE ft MATCH 'qui*' ORDER BY rowid",
				"SELECT count(*) FROM tri WHERE tri MATCH 'bet'",
				"SELECT rowid FROM por WHERE por MATCH 'run' ORDER BY rowid",
				"SELECT count(*) FROM ft_content",
			},
		},
		{
			name: "full text external and contentless",
			setup: `CREATE TABLE docs(id INTEGER PRIMARY KEY, txt TEXT);
			INSERT INTO docs VALUES(1, 'red green'), (2, 'green blue');
			CREATE VIRTUAL TABLE ext USING fts5(txt, content='docs', content_rowid='id');
			INSERT INTO ext(ext) VALUES('rebuild');
			CREATE VIRTUAL TABLE cl USING fts5(body, content='');
			INSERT INTO cl(rowid, body) VALUES(1, 'alpha beta'), (2, 'gamma alpha');`,
			probes: []string{
				"SELECT rowid FROM ext WHERE ext MATCH 'green' ORDER BY rowid",
				"SELECT count(*) FROM ext WHERE ext MATCH 'red'",
				"SELECT count(*) FROM cl WHERE cl MATCH 'alpha'",
				"SELECT count(*) FROM cl",
			},
		},
		{
			name: "rtree",
			setup: `CREATE VIRTUAL TABLE r USING rtree(id, x1, x2, y1, y2);
			INSERT INTO r VALUES(1, 0, 1, 0, 1), (2, 10, 11, 10, 11), (3, 0.5, 0.7, 0.5, 0.7);`,
			probes: []string{
				"SELECT id FROM r WHERE x1 <= 1 AND x2 >= 0.9 ORDER BY id",
				"SELECT count(*) FROM r",
			},
		},
		{
			// A row wider than the decoder's value-slice capacity boundaries. The record
			// decoder once added a phantom NULL at each boundary, which a read-modify-write
			// wrote into the file.
			name: "wide rows",
			setup: `CREATE TABLE w12(c0,c1,c2,c3,c4,c5,c6,c7,c8,c9,c10,c11);
			INSERT INTO w12 VALUES(1,2,3,4,5,6,7,8,9,10,11,12);
			UPDATE w12 SET c0=c0, c11=c11, c8=c8;
			CREATE TABLE w33(d0,d1,d2,d3,d4,d5,d6,d7,d8,d9,d10,d11,d12,d13,d14,d15,d16,d17,
				d18,d19,d20,d21,d22,d23,d24,d25,d26,d27,d28,d29,d30,d31,d32);
			INSERT INTO w33 VALUES(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,
				25,26,27,28,29,30,31,32,33);
			UPDATE w33 SET d0=d0, d32=d32, d16=d16;`,
			probes: []string{
				"SELECT * FROM w12",
				"SELECT * FROM w33",
				"SELECT count(*), max(c11), max(d32) FROM w12, w33",
			},
		},
		{
			name: "overflow values and small pages",
			setup: `CREATE TABLE big(id INTEGER PRIMARY KEY, t TEXT, b BLOB);
			INSERT INTO big VALUES(1, printf('%.*c', 40000, 'x'), zeroblob(5000));
			INSERT INTO big VALUES(2, 'small', X'0102');`,
			probes: []string{
				"SELECT id, length(t), length(b) FROM big ORDER BY id",
				"SELECT count(*) FROM big WHERE t LIKE 'xxxx%'",
			},
		},
		{
			name:     "small pages and overflow",
			pageSize: 512,
			setup: `CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b INT);
			INSERT INTO t VALUES(1, printf('%.*c', 3000, 'a'), 1);
			INSERT INTO t VALUES(2, 'short', 2);
			CREATE INDEX t_b ON t(b);
			CREATE TABLE w(k TEXT, v BLOB, PRIMARY KEY(k)) WITHOUT ROWID;
			INSERT INTO w VALUES('k1', zeroblob(1200)), ('k2', X'00');`,
			probes: []string{
				"SELECT id, length(a), b FROM t ORDER BY id",
				"SELECT k, length(v) FROM w ORDER BY k",
				"SELECT count(*) FROM t WHERE b = 2",
				"PRAGMA page_size",
			},
		},
		{
			name: "autoincrement unicode and nulls",
			setup: `CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, s TEXT, n INT);
			INSERT INTO t(s, n) VALUES('', NULL), ('Ünïcödé ✓', 0), (NULL, -1);
			DELETE FROM t WHERE id = 2;
			INSERT INTO t(s, n) VALUES('after delete', 42);
			CREATE TABLE u(v TEXT COLLATE NOCASE PRIMARY KEY, w INT) WITHOUT ROWID;
			INSERT INTO u VALUES('Ä', 1), ('ä', 2), ('B', 3);`,
			probes: []string{
				"SELECT id, quote(s), n FROM t ORDER BY id",
				"SELECT seq FROM sqlite_sequence WHERE name = 't'",
				"SELECT v, w FROM u ORDER BY v",
				"SELECT count(*) FROM u WHERE v = 'ä'",
			},
		},
		{
			name: "many tables",
			setup: func() string {
				// The case is a schema that spans pages, not durability, and 120 autocommits
				// spent most of its five seconds waiting for the disk. Both engines accept
				// the pragma and neither records it in the file.
				var b strings.Builder
				b.WriteString("PRAGMA synchronous=OFF;\n")
				for i := 0; i < 60; i++ {
					b.WriteString("CREATE TABLE t")
					b.WriteString(strconv.Itoa(i))
					b.WriteString("(a INT, b TEXT);\n")
					b.WriteString("INSERT INTO t")
					b.WriteString(strconv.Itoa(i))
					b.WriteString(" VALUES(")
					b.WriteString(strconv.Itoa(i))
					b.WriteString(", 'v")
					b.WriteString(strconv.Itoa(i))
					b.WriteString("');\n")
				}
				return b.String()
			}(),
			probes: []string{
				"SELECT count(*) FROM sqlite_master WHERE type = 'table'",
				"SELECT a, b FROM t59",
				"SELECT sum(a) FROM t42",
			},
		},
		{
			name: "wal mode",
			setup: `PRAGMA journal_mode = wal;
			CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT);
			INSERT INTO t VALUES(1, 'one'), (2, 'two');
			UPDATE t SET v = 'two!' WHERE id = 2;`,
			probes: []string{
				"SELECT id, v FROM t ORDER BY id",
				"PRAGMA journal_mode",
			},
		},
	}
}

func TestFormatCompatibility(t *testing.T) {
	dir := t.TempDir()
	for _, c := range formatCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ourPath := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "_")+"_ours.db")
			oraPath := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "_")+"_c.db")

			db, err := Create(ourPath, Options{PageSize: c.pageSize})
			if err != nil {
				t.Fatal(err)
			}
			noSync(t, db)
			if _, err := db.Exec(c.setup); err != nil {
				t.Fatalf("our engine: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			runSQLite(t, oraPath, c.setup)
			runSQLite(t, ourPath, "PRAGMA integrity_check;") // fails the test if C rejects the file

			ours, err := Open(ourPath)
			if err != nil {
				t.Fatalf("reopen ours: %v", err)
			}
			defer ours.Close()
			onC, err := Open(oraPath)
			if err != nil {
				t.Fatalf("open C file: %v", err)
			}
			defer onC.Close()

			for _, q := range append([]string{"PRAGMA integrity_check"}, c.probes...) {
				mine := strings.TrimSpace(queryText(t, ours, q))
				cOnMine := strings.TrimSpace(runSQLite(t, ourPath, q+";"))
				if mine != cOnMine {
					t.Errorf("%s\n our engine on our file: %q\n C library on our file: %q", q, mine, cOnMine)
				}
				mineOnC := strings.TrimSpace(queryText(t, onC, q))
				cOnC := strings.TrimSpace(runSQLite(t, oraPath, q+";"))
				if mineOnC != cOnC {
					t.Errorf("%s\n our engine on the C file: %q\n C library on the C file: %q", q, mineOnC, cOnC)
				}
			}
		})
	}
}

// randomFormatWorkload builds a set of statements with a seeded generator: a few
// tables with mixed column types, an index, a trigger and a full text table,
// then inserts, updates and deletes. The statements use only constructs both
// engines accept, so any difference afterwards is a difference in the files.
func randomFormatWorkload(seed uint64) string {
	state := seed
	next := func(n int) int {
		state = state*6364136223846793005 + 1442695040888963407
		return int((state >> 33) % uint64(n))
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE t(id INTEGER PRIMARY KEY, n INT, s TEXT, r REAL, bl BLOB);\n")
	b.WriteString("CREATE INDEX t_n ON t(n);\n")
	b.WriteString("CREATE TABLE log(id INTEGER PRIMARY KEY, what TEXT, id2 INT);\n")
	b.WriteString("CREATE TRIGGER t_ai AFTER INSERT ON t BEGIN INSERT INTO log(what, id2) VALUES('i', NEW.id); END;\n")
	b.WriteString("CREATE VIRTUAL TABLE ft USING fts5(body);\n")
	words := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	for i := 1; i <= 120; i++ {
		switch next(6) {
		case 0:
			b.WriteString("INSERT OR IGNORE INTO t(id, n, s, r) VALUES(" + strconv.Itoa(i) + ", " + strconv.Itoa(next(100)-50) + ", 's" + strconv.Itoa(next(1000)) + "', " + strconv.FormatFloat(float64(next(1000))/8, 'f', 3, 64) + ");\n")
		case 1:
			b.WriteString("INSERT INTO t(n) VALUES(" + strconv.Itoa(next(100)) + ");\n")
		case 2:
			b.WriteString("UPDATE t SET n = n + " + strconv.Itoa(next(10)) + " WHERE id = " + strconv.Itoa(1+next(100)) + ";\n")
		case 3:
			b.WriteString("DELETE FROM t WHERE id = " + strconv.Itoa(1+next(100)) + ";\n")
		case 4:
			b.WriteString("INSERT OR REPLACE INTO t(id, n, s) VALUES(" + strconv.Itoa(1+next(100)) + ", " + strconv.Itoa(next(50)) + ", 'r" + strconv.Itoa(next(50)) + "');\n")
		default:
			b.WriteString("INSERT INTO ft(body) VALUES('" + words[next(len(words))] + " " + words[next(len(words))] + " " + strconv.Itoa(i) + "');\n")
		}
	}
	b.WriteString("DELETE FROM t WHERE n IS NULL;\n")
	return b.String()
}

// The same random workload run by both engines leaves files each engine reads
// identically.
func TestFormatRandomWorkload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seeds := []uint64{1, 42, 1234}
	if v := os.Getenv("FORMAT_SEEDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seeds = seeds[:0]
			for i := 1; i <= n; i++ {
				seeds = append(seeds, uint64(i)*37)
			}
		}
	}
	for _, seed := range seeds {
		setup := randomFormatWorkload(seed)
		ourPath := filepath.Join(dir, "r_ours_"+strconv.FormatUint(seed, 10)+".db")
		oraPath := filepath.Join(dir, "r_c_"+strconv.FormatUint(seed, 10)+".db")
		db, err := Create(ourPath, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(setup); err != nil {
			t.Fatalf("seed %d: our engine: %v", seed, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		runSQLite(t, oraPath, setup)
		probes := []string{
			"SELECT count(*), sum(n), sum(length(s)), sum(length(bl)) FROM t",
			"SELECT count(*) FROM log",
			"SELECT group_concat(id) FROM (SELECT id FROM t WHERE n > 10 ORDER BY id LIMIT 5)",
			"SELECT count(*) FROM ft WHERE ft MATCH 'alpha'",
			"SELECT count(*) FROM ft WHERE ft MATCH 'zeta*'",
			"SELECT id FROM t ORDER BY n DESC, id LIMIT 3",
		}
		ours, err := Open(ourPath)
		if err != nil {
			t.Fatal(err)
		}
		onC, err := Open(oraPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range append([]string{"PRAGMA integrity_check"}, probes...) {
			if got, want := strings.TrimSpace(queryText(t, ours, q)), strings.TrimSpace(runSQLite(t, ourPath, q+";")); got != want {
				t.Errorf("seed %d, %s\n our engine on our file: %q\n C library on our file: %q", seed, q, got, want)
			}
			noSync(t, db)
			if got, want := strings.TrimSpace(queryText(t, onC, q)), strings.TrimSpace(runSQLite(t, oraPath, q+";")); got != want {
				t.Errorf("seed %d, %s\n our engine on the C file: %q\n C library on the C file: %q", seed, q, got, want)
			}
		}
		ours.Close()
		onC.Close()
	}
}
