// Command benchcmp runs the same workloads as benchc.c through this engine.
//
// The shell script next to this file builds both programs and prints the
// times side by side.
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	sqlite "github.com/ccw-1/sqlite"
)

func die(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func must(res sqlite.Result, err error) sqlite.Result {
	die(err)
	return res
}

// setupRows creates t with n rows and an index on c.
func setupRows(db *sqlite.DB, n int, indexed bool) {
	_, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)")
	die(err)
	tx, err := db.Begin()
	die(err)
	st, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
	die(err)
	for i := 0; i < n; i++ {
		must(st.Exec("some value", float64(i)))
	}
	die(st.Close())
	die(tx.Commit())
	if indexed {
		_, err = db.Exec("CREATE INDEX ti ON t(c)")
		die(err)
	}
}

func main() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: benchcmp WORKLOAD DB N")
		os.Exit(2)
	}
	work := os.Args[1]
	path := os.Args[2]
	n, _ := strconv.Atoi(os.Args[3])
	os.Remove(path)
	os.Remove(path + "-wal")
	os.Remove(path + "-shm")

	db, err := sqlite.Create(path, sqlite.Options{})
	die(err)
	defer db.Close()

	var t0, t1 time.Time
	sink := int64(0)

	switch work {
	case "insert":
		_, err = db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)")
		die(err)
		tx, err := db.Begin()
		die(err)
		st, err := tx.Prepare("INSERT INTO t VALUES(NULL,?,?)")
		die(err)
		t0 = time.Now()
		for i := 0; i < n; i++ {
			must(st.Exec("some value", float64(i)))
		}
		t1 = time.Now()
		die(tx.Commit())
		die(st.Close())
	case "scan":
		setupRows(db, n, false)
		st, err := db.Prepare("SELECT a,b,c FROM t")
		die(err)
		t0 = time.Now()
		rows, err := st.Query()
		die(err)
		for rows.Next() {
			vals := rows.Values()
			sink += vals[0].Int
			sink += int64(len(vals[1].Bytes))
			sink += int64(vals[2].Float)
		}
		die(rows.Err())
		rows.Close()
		t1 = time.Now()
		die(st.Close())
	case "scanstream":
		// The same scan through QueryStream, which reads rows lazily like the C library's
		// sqlite3_step. The "scan" case above materialises its result, which the C side does
		// not, so this is the like-for-like comparison.
		setupRows(db, n, false)
		t0 = time.Now()
		rows, err := db.QueryStream("SELECT a,b,c FROM t")
		die(err)
		for rows.Next() {
			vals := rows.Values()
			sink += vals[0].Int
			sink += int64(len(vals[1].Bytes))
			sink += int64(vals[2].Float)
		}
		die(rows.Err())
		rows.Close()
		t1 = time.Now()
	case "lookup":
		setupRows(db, n, true)
		st, err := db.Prepare("SELECT b FROM t WHERE c=?")
		die(err)
		t0 = time.Now()
		for i := 0; i < n; i++ {
			rows, err := st.Query(float64(i % n))
			die(err)
			if rows.Next() {
				sink += int64(len(rows.Values()[0].Bytes))
			}
			die(rows.Err())
			rows.Close()
		}
		t1 = time.Now()
		die(st.Close())
	case "update":
		setupRows(db, n, false)
		tx, err := db.Begin()
		die(err)
		st, err := tx.Prepare("UPDATE t SET b=? WHERE a=?")
		die(err)
		t0 = time.Now()
		for i := 0; i < n; i++ {
			must(st.Exec("changed", int64(i+1)))
		}
		t1 = time.Now()
		die(tx.Commit())
		die(st.Close())
	case "join":
		_, err = db.Exec("CREATE TABLE u(k INTEGER PRIMARY KEY, x REAL)")
		die(err)
		_, err = db.Exec("CREATE TABLE v(k INTEGER PRIMARY KEY, x REAL)")
		die(err)
		tx, err := db.Begin()
		die(err)
		su, err := tx.Prepare("INSERT INTO u VALUES(?,?)")
		die(err)
		for i := 0; i < n; i++ {
			must(su.Exec(int64(i+1), float64(i)))
		}
		die(su.Close())
		sv, err := tx.Prepare("INSERT INTO v VALUES(?,?)")
		die(err)
		for i := 0; i < n; i++ {
			must(sv.Exec(int64(i+1), float64(i)*2))
		}
		die(sv.Close())
		die(tx.Commit())
		st, err := db.Prepare("SELECT count(*), sum(v.x) FROM u JOIN v ON v.k=u.k")
		die(err)
		t0 = time.Now()
		rows, err := st.Query()
		die(err)
		for rows.Next() {
			vals := rows.Values()
			sink += vals[0].Int
			sink += int64(vals[1].Float)
		}
		die(rows.Err())
		rows.Close()
		t1 = time.Now()
		die(st.Close())
	case "group":
		setupRows(db, n, false)
		st, err := db.Prepare("SELECT CAST(c AS INTEGER)%10, count(*), sum(c) FROM t GROUP BY 1")
		die(err)
		t0 = time.Now()
		rows, err := st.Query()
		die(err)
		for rows.Next() {
			vals := rows.Values()
			sink += vals[1].Int
			sink += int64(vals[2].Float)
		}
		die(rows.Err())
		rows.Close()
		t1 = time.Now()
		die(st.Close())
	case "order":
		setupRows(db, n, false)
		st, err := db.Prepare("SELECT a,b,c FROM t ORDER BY b, a LIMIT 100")
		die(err)
		t0 = time.Now()
		rows, err := st.Query()
		die(err)
		for rows.Next() {
			sink += rows.Values()[0].Int
		}
		die(rows.Err())
		rows.Close()
		t1 = time.Now()
		die(st.Close())
	default:
		fmt.Fprintf(os.Stderr, "unknown workload %s\n", work)
		os.Exit(2)
	}
	if sink == 42 {
		fmt.Fprintln(os.Stderr, " ")
	}
	fmt.Printf("%.0f\n", float64(t1.Sub(t0)))
}
