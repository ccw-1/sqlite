package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStrftimeVerbs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dt.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT strftime('%Y-%m-%d %H:%M:%S %f %j %w %u %W %U %V %G %g','2024-03-05 07:08:09.123')",
		"SELECT strftime('%e|%k|%I|%l|%p|%P|%R|%T|%s|%J|%y','2024-03-05 07:08:09.123')",
		"SELECT strftime('%Y-%m-%d','2024-03-05','+1 month','-2 days')",
		"SELECT strftime('%Y-%m-%d %H:%M','2024-03-05','+01:30')",
	}
	for _, q := range queries {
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
	if rows, err := db.Query("SELECT strftime('%C','2024-01-01')"); err != nil {
		t.Fatal(err)
	} else if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "" {
		t.Errorf("unsupported verb = %q, want NULL", got)
	}
}

func TestLocaltimeUTC(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("TST", -5*3600)
	defer func() { time.Local = old }()
	db, err := Create(filepath.Join(t.TempDir(), "tz.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"SELECT datetime('2024-03-05 12:00:00','localtime')",
		"SELECT datetime('2024-03-05 07:00:00','utc')",
		"SELECT datetime('2024-03-05 12:00:00','utc','localtime')",
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(rowsText(collect(t, rows))); got == "" {
			t.Errorf("%s returned NULL", q)
		}
	}
}
