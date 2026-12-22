package sqlite

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Review finding P4: the driver serialised every statement through one mutex, so a
// database/sql program got no parallel reads. Reads now take the engine shared; a
// write or a transaction still holds it exclusively.
func TestDriverParallelReads(t *testing.T) {
	if _, err := sql.Open("sqlite", ":memory:"); err != nil {
		t.Fatalf("driver registration: %v", err)
	}
	path := filepath.Join(t.TempDir(), "par.db")
	sdb, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	sdb.SetMaxOpenConns(4)
	if _, err := sdb.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	// A scalar function that blocks until both goroutines are inside the engine. If
	// the driver serialised the two reads, the first would never see the second.
	var (
		mu       sync.Mutex
		inFlight int
		sawBoth  = make(chan struct{})
	)
	eng, err := openSharedForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	if eng == nil {
		t.Fatal("no engine behind the handle")
	}
	if err := eng.RegisterFunction("barrier", 0, func(args []Value) (Value, error) {
		mu.Lock()
		inFlight++
		if inFlight == 2 {
			close(sawBoth)
		}
		mu.Unlock()
		select {
		case <-sawBoth:
		case <-time.After(2 * time.Second):
			return Null(), ErrBusy
		}
		return Int(1), nil
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var n int
			errs <- sdb.QueryRow("SELECT barrier()").Scan(&n)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("two reads through database/sql did not run at the same time")
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("query: %v", err)
		}
	}
}

// openSharedForTest returns the engine behind the database path, so a test can register a
// function on it. It must take the path rather than scan the shared map: several tests hold
// engines at once, and registering the function on another test's engine makes this test's
// queries fail with "no such function".
func openSharedForTest(path string) (*DB, error) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s := shared[path]; s != nil && s.refs > 0 {
		return s.db, nil
	}
	return nil, nil
}
