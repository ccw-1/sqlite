package sqlite

import (
	"reflect"
	"testing"
)

func TestRawProjectionProgram(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawprog.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL, d BLOB)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one',1.5,x'0102')")
	mustExecT(t, db, "INSERT INTO t VALUES(2,'two',2.5,x'0304')")
	for _, q := range []string{
		"SELECT c, a FROM t",
		"SELECT d, c, b, a FROM t",
		"SELECT c, c FROM t",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if rows.prog == nil {
			t.Fatalf("%s: projection did not compile", q)
		}
		var got [][]Value
		for rows.Next() {
			got = append(got, append([]Value(nil), rows.Values()...))
		}
		rows.Close()
		if len(got) != 2 {
			t.Fatalf("%s: %d rows", q, len(got))
		}
		want0 := []Value{Float(1.5), Int(1)}
		if q == "SELECT d, c, b, a FROM t" {
			want0 = []Value{{Kind: KindBlob, Bytes: []byte{1, 2}}, Float(1.5), Text("one"), Int(1)}
		}
		if q == "SELECT c, c FROM t" {
			want0 = []Value{Float(1.5), Float(1.5)}
		}
		if !reflect.DeepEqual(got[0], want0) {
			t.Fatalf("%s: first row %+v, want %+v", q, got[0], want0)
		}
	}
}

func TestRawProjectionFallsBackForAddedColumns(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawprog_alter.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a, b)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,2)")
	mustExecT(t, db, "ALTER TABLE t ADD COLUMN c DEFAULT 7")
	for _, q := range []string{"SELECT c FROM t", "SELECT c FROM t WHERE c > 0", "SELECT count(*) FROM t WHERE c > 0"} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", q)
		}
		want := int64(7)
		if q == "SELECT count(*) FROM t WHERE c > 0" {
			want = 1
		}
		if got := rows.Values()[0]; got.Kind != KindInt || got.Int != want {
			t.Fatalf("%s: added column = %+v, want %d", q, got, want)
		}
		rows.Close()
	}
}

func TestRawExpressionProgram(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawexpr.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one',1.5)")
	cases := []struct {
		q    string
		want []Value
	}{
		{"SELECT c + 1 FROM t", []Value{Float(2.5)}},
		{"SELECT b || '!' FROM t", []Value{Text("one!")}},
		{"SELECT a + 1, c * 2 FROM t", []Value{Int(2), Float(3)}},
		{"SELECT CASE WHEN c > 1 THEN b ELSE 'x' END FROM t", []Value{Text("one")}},
		{"SELECT rowid + 1 FROM t", []Value{Int(2)}},
	}
	for _, tc := range cases {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if rows.prog == nil || rows.prog.exprs == nil {
			t.Fatalf("%s: expression projection did not compile", tc.q)
		}
		if tc.want == nil {
			if rows.Next() {
				t.Fatalf("%s: unexpected row", tc.q)
			}
			rows.Close()
			continue
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", tc.q)
		}
		if got := rows.Values(); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.q, got, tc.want)
		}
		rows.Close()
	}
}

func TestRawProjectionFilter(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawfilter.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one',1.5)")
	mustExecT(t, db, "INSERT INTO t VALUES(2,'two',2.5)")
	mustExecT(t, db, "INSERT INTO t VALUES(3,'three',3.5)")
	cases := []struct {
		q    string
		want []Value
	}{
		{"SELECT c FROM t WHERE c > 3", []Value{Float(3.5)}},
		{"SELECT a, c FROM t WHERE b = 'two'", []Value{Int(2), Float(2.5)}},
		{"SELECT c FROM t WHERE a + 1 = 3", []Value{Float(2.5)}},
		{"SELECT c FROM t WHERE c > 1 LIMIT 1", []Value{Float(1.5)}},
		{"SELECT c FROM t WHERE c > 1 LIMIT 1 OFFSET 1", []Value{Float(2.5)}},
	}
	for _, tc := range cases {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if rows.prog == nil {
			t.Fatalf("%s: projection did not compile", tc.q)
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", tc.q)
		}
		if got := rows.Values(); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.q, got, tc.want)
		}
		if rows.Next() {
			t.Fatalf("%s: extra row", tc.q)
		}
		rows.Close()
	}
}

func TestRawCountFilter(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawcount.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one',1.5)")
	mustExecT(t, db, "INSERT INTO t VALUES(2,'two',2.5)")
	mustExecT(t, db, "INSERT INTO t VALUES(3,'three',3.5)")
	for _, tc := range []struct {
		q    string
		want []Value
	}{
		{"SELECT count(*) FROM t WHERE c > 1", []Value{Int(3)}},
		{"SELECT count(*) FROM t WHERE c > 2", []Value{Int(2)}},
		{"SELECT count(*) FROM t WHERE c > 1 LIMIT 1", []Value{Int(3)}},
		{"SELECT count(*) FROM t WHERE c > 1 LIMIT 0", nil},
		{"SELECT count(*) FROM t WHERE c > 1 LIMIT 1 OFFSET 1", nil},
		{"SELECT count(*) FROM t WHERE a > 1", []Value{Int(2)}},
		{"SELECT count(*) FROM t WHERE a >= 2 AND c > 3", []Value{Int(1)}},
		{"SELECT count(*) FROM t WHERE a BETWEEN 1 AND 2", []Value{Int(2)}},
		{"SELECT count(*) FROM t WHERE a IN (1,3)", []Value{Int(2)}},
		{"SELECT count(*) FROM t WHERE a > 1 AND a < 3", []Value{Int(1)}},
		{"SELECT count(*) FROM t WHERE a > 1 LIMIT 0", nil},
	} {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if tc.want == nil {
			if rows.Next() {
				t.Fatalf("%s: unexpected row", tc.q)
			}
			rows.Close()
			continue
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", tc.q)
		}
		if got := rows.Values(); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.q, got, tc.want)
		}
		rows.Close()
	}
}

func TestRawOrderLimit(t *testing.T) {
	db, err := Create(t.TempDir()+"/raworder.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT, d REAL)")
	cs := []any{5, 3, nil, 5, 1, 3, 5, 1, 3, 5, 1, nil}
	for i, c := range cs {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?,?,?)", i+1, "row"+string(rune('a'+i)), c, float64(i)+0.5); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		q   string
		raw bool
	}{
		{"SELECT a, c FROM t WHERE c >= 1 ORDER BY c DESC, d ASC LIMIT 4 OFFSET 2", true},
		{"SELECT a, c FROM t WHERE c >= 1 ORDER BY c DESC, a ASC LIMIT 4 OFFSET 2", true},
		{"SELECT a, c FROM t ORDER BY rowid DESC LIMIT 4", false},
		{"SELECT a, c FROM t ORDER BY a DESC LIMIT 4", false},
		{"SELECT a, c * 2 FROM t WHERE c >= 1 ORDER BY c * 2 DESC, d ASC LIMIT 5 OFFSET 1", true},
		{"SELECT a, c FROM t ORDER BY c DESC NULLS LAST, d ASC LIMIT 3", true},
		{"SELECT a, b FROM t ORDER BY b DESC, d ASC LIMIT 4 OFFSET 1", true},
		{"SELECT a, c FROM t ORDER BY c ASC, d DESC LIMIT 3 OFFSET 10", true},
		{"SELECT a, c FROM t ORDER BY c DESC, d ASC LIMIT 5000", false},
		{"SELECT a, c FROM t WHERE a > 8 ORDER BY c DESC, d DESC LIMIT 2", true},
		{"SELECT a, c FROM t WHERE a BETWEEN 3 AND 8 ORDER BY c DESC, d DESC LIMIT 2", true},
	}
	for _, tc := range cases {
		collect := func(checkRaw bool) [][]Value {
			rows, err := db.Query(tc.q)
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			defer rows.Close()
			if checkRaw && tc.raw && len(rows.raw) == 0 {
				t.Fatalf("%s: raw ordered scan was not used", tc.q)
			}
			if checkRaw && !tc.raw && len(rows.raw) != 0 {
				t.Fatalf("%s: raw ordered scan should not be used", tc.q)
			}
			var got [][]Value
			for rows.Next() {
				got = append(got, append([]Value(nil), rows.Values()...))
			}
			return got
		}
		got := collect(true)
		mustExecT(t, db, "CREATE INDEX tc ON t(c)")
		fallback := collect(false)
		mustExecT(t, db, "DROP INDEX tc")
		if !reflect.DeepEqual(got, fallback) {
			t.Fatalf("%s:\nraw: %+v\nfallback: %+v", tc.q, got, fallback)
		}
	}
}

func TestRawScanLeavesIndexedTablesToPlanner(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawindex.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	mustExecT(t, db, "CREATE INDEX tc ON t(c)")
	for _, v := range []int{300, 100, 200, 400, 150} {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(NULL,'x',?)", v); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		q    string
		want []int64
	}{
		{"SELECT c FROM t WHERE c>100", []int64{150, 200, 300, 400}},
		{"SELECT c FROM t WHERE c>=150", []int64{150, 200, 300, 400}},
		{"SELECT c FROM t WHERE c>100 AND c<400", []int64{150, 200, 300}},
		{"SELECT c FROM t WHERE c=150", []int64{150}},
	} {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if len(rows.raw) != 0 {
			t.Fatalf("%s: raw scan used on an indexed table", tc.q)
		}
		var got []int64
		for rows.Next() {
			got = append(got, rows.Values()[0].Int)
		}
		rows.Close()
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestRawScanUsesUnrelatedIndex(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawunrelated.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE u(a INTEGER PRIMARY KEY, b TEXT, c INT, d INT)")
	mustExecT(t, db, "CREATE INDEX ud ON u(d)")
	for _, v := range []int{300, 100, 200, 400, 150} {
		if _, err := db.ExecArgs("INSERT INTO u VALUES(NULL,'x',?,0)", v); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		q    string
		raw  bool
		want []int64
	}{
		{"SELECT c FROM u WHERE c>100", true, []int64{300, 200, 400, 150}},
		{"SELECT c FROM u WHERE c>100 ORDER BY c DESC LIMIT 3", true, []int64{400, 300, 200}},
		{"SELECT c FROM u WHERE d=0", false, []int64{300, 100, 200, 400, 150}},
	} {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if tc.raw && len(rows.raw) == 0 {
			t.Fatalf("%s: raw scan not used with an unrelated index", tc.q)
		}
		if !tc.raw && len(rows.raw) != 0 {
			t.Fatalf("%s: raw scan used instead of the indexed plan", tc.q)
		}
		var got []int64
		for rows.Next() {
			got = append(got, rows.Values()[0].Int)
		}
		rows.Close()
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestRawOrderTiesKeepScanOrder(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawties.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c INT)")
	cs := []int{1, 5, 1, 5, 1, 9, 5, 9, 5, 9}
	for i, c := range cs {
		if _, err := db.ExecArgs("INSERT INTO t VALUES(?,?,?)", i+1, "x", c); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Query("SELECT a, c FROM t ORDER BY c LIMIT 5")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.raw) == 0 {
		t.Fatal("raw ordered scan was not used")
	}
	var got []int64
	for rows.Next() {
		got = append(got, rows.Values()[0].Int)
	}
	rows.Close()
	want := []int64{1, 3, 5, 2, 4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rowid order for equal keys = %v, want %v", got, want)
	}
}

func TestRawCompiledFilter(t *testing.T) {
	db, err := Create(t.TempDir()+"/rawcompiledfilter.db", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL, d INT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'one',1.5,5)")
	mustExecT(t, db, "INSERT INTO t VALUES(2,'two',2.5,10)")
	mustExecT(t, db, "INSERT INTO t VALUES(3,'three',3.5,15)")
	mustExecT(t, db, "INSERT INTO t VALUES(4,NULL,NULL,NULL)")
	cases := []struct {
		q        string
		want     int64
		compiled bool
	}{
		{"SELECT count(*) FROM t WHERE c > 1", 3, true},
		{"SELECT count(*) FROM t WHERE c >= 2 AND d < 15", 1, true},
		{"SELECT count(*) FROM t WHERE c > 1 OR d = 15", 3, true},
		{"SELECT count(*) FROM t WHERE NOT c = 1", 3, true},
		{"SELECT count(*) FROM t WHERE b = 'two'", 1, true},
		{"SELECT count(*) FROM t WHERE a > 1", 3, true},
		{"SELECT count(*) FROM t WHERE d IS NULL", 1, true},
		{"SELECT count(*) FROM t WHERE d IS NOT NULL", 3, true},
		{"SELECT count(*) FROM t WHERE d IS TRUE", 3, true},
		{"SELECT count(*) FROM t WHERE d IS FALSE", 0, true},
		{"SELECT count(*) FROM t WHERE c > 1 AND (d IS NULL OR d > 10)", 1, true},
		{"SELECT count(*) FROM t WHERE NOT (c > 1 AND d < 15)", 1, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN 1 AND 2", 1, true},
		{"SELECT count(*) FROM t WHERE c NOT BETWEEN 1 AND 2", 2, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN 1.5 AND 3.5", 3, true},
		{"SELECT count(*) FROM t WHERE a BETWEEN 2 AND 3", 2, true},
		{"SELECT count(*) FROM t WHERE b BETWEEN 'a' AND 'z'", 3, true},
		{"SELECT count(*) FROM t WHERE d BETWEEN 5 AND 15", 3, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN NULL AND 2", 0, false},
		{"SELECT count(*) FROM t WHERE c BETWEEN 1 AND NULL", 0, false},
		{"SELECT count(*) FROM t WHERE c BETWEEN d AND 3", 0, true},
		{"SELECT count(*) FROM t WHERE b LIKE 't%'", 2, true},
		{"SELECT count(*) FROM t WHERE b GLOB 't*'", 2, true},
		{"SELECT count(*) FROM t WHERE b NOT LIKE 't%'", 1, true},
		{"SELECT count(*) FROM t WHERE b LIKE '%e'", 2, true},
		{"SELECT count(*) FROM t WHERE b LIKE 't%' ESCAPE '\\\\'", 2, true},
		{"SELECT count(*) FROM t WHERE b LIKE NULL", 0, false},
		{"SELECT count(*) FROM t WHERE b LIKE c", 0, false},
		{"SELECT count(*) FROM t WHERE c + 0 > 1", 3, false},
		{"SELECT count(*) FROM t WHERE c IN (1.5,3.5)", 2, true},
		{"SELECT count(*) FROM t WHERE c NOT IN (1.5,3.5)", 1, true},
		{"SELECT count(*) FROM t WHERE c IN (1.5,NULL)", 1, true},
		{"SELECT count(*) FROM t WHERE c NOT IN (1.5,NULL)", 0, true},
		{"SELECT count(*) FROM t WHERE c IN (1.5,3.5,5.5)", 2, true},
		{"SELECT count(*) FROM t WHERE c IN (d,3)", 0, false},
		{"SELECT count(*) FROM t WHERE c NOT IN (d,3)", 3, false},
		{"SELECT count(*) FROM t WHERE b IN ('one','three')", 2, true},
		{"SELECT count(*) FROM t WHERE a IN (1,3)", 2, true},
		{"SELECT count(*) FROM t WHERE a NOT IN (1,3)", 2, true},
		{"SELECT count(*) FROM t WHERE c IS 2.5", 1, true},
		{"SELECT count(*) FROM t WHERE c IS NOT 2.5", 3, true},
		{"SELECT count(*) FROM t WHERE c IS DISTINCT FROM 2.5", 3, true},
		{"SELECT count(*) FROM t WHERE c IS NOT DISTINCT FROM 2.5", 1, true},
		{"SELECT count(*) FROM t WHERE c < d", 3, true},
		{"SELECT count(*) FROM t WHERE c > d", 0, true},
		{"SELECT count(*) FROM t WHERE c < d OR d IS NULL", 4, true},
		{"SELECT count(*) FROM t WHERE a < c", 3, true},
		{"SELECT count(*) FROM t WHERE c < a", 0, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN 1 AND d", 3, true},
		{"SELECT count(*) FROM t WHERE c NOT BETWEEN 1 AND d", 0, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN d AND d", 0, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN d AND 100", 0, true},
		{"SELECT count(*) FROM t WHERE c BETWEEN 1 AND 100", 3, true},
		{"SELECT count(*) FROM t WHERE c NOT BETWEEN 1 AND 100", 0, true},
		{"SELECT count(*) FROM t WHERE c IN (1.5,3.5) AND d > 5", 1, true},
		{"SELECT count(*) FROM t WHERE c IN (1.5,3.5) OR d = 5", 2, true},
	}
	for _, tc := range cases {
		q, err := parseSelect(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		tab, err := db.Table("t")
		if err != nil {
			t.Fatal(err)
		}
		if err := q.resolve(tab); err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		prog := compileRawProgram(tab, []qexpr{q.where})
		if (prog != nil && prog.filter != nil) != tc.compiled {
			t.Fatalf("%s: compiled = %v, want %v", tc.q, prog != nil && prog.filter != nil, tc.compiled)
		}
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", tc.q)
		}
		if got := rows.Values()[0]; got.Kind != KindInt || got.Int != tc.want {
			t.Fatalf("%s: got %+v, want %d", tc.q, got, tc.want)
		}
		rows.Close()
	}
}
