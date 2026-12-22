package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTempStoreDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tempDir := filepath.Join(dir, "temp")
	if err := os.Mkdir(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA temp_store_directory='" + tempDir + "'"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("PRAGMA temp_store_directory")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != tempDir {
		t.Fatalf("temp_store_directory: %q", got)
	}
	tmp, err := db.ensureTemp()
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Dir(db.tempPath); got != tempDir {
		t.Fatalf("temp database dir: %q want %q", got, tempDir)
	}
	if _, err := tmp.Exec("CREATE TEMP TABLE t(a)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ATTACH ':memory:' AS m"); err != nil {
		t.Fatal(err)
	}
	if got := filepath.Dir(db.attachedTemp[foldName("m")]); got != tempDir {
		t.Fatalf("attached memory dir: %q want %q", got, tempDir)
	}
	if _, err := db.Exec("PRAGMA temp_store_directory='/definitely/not/a/dir'"); err == nil {
		t.Fatal("invalid temp_store_directory accepted")
	}
	if _, err := db.Exec("PRAGMA temp_store_directory=''"); err != nil {
		t.Fatal(err)
	}
}
