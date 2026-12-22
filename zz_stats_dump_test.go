package sqlite

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestZZStatsDump(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "s.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a,b); CREATE INDEX ta ON t(a); INSERT INTO t VALUES(1,2),(3,4); ANALYZE;"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := db.Dump(&buf, nil); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "stat") || strings.HasPrefix(line, "ANALYZE") {
			t.Logf("dump: %s", line)
		}
	}
	t.Logf("stat1 rows=%s", trimRows(queryText(t, db, "SELECT count(*) FROM sqlite_stat1")))
}
