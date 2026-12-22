package sqlite

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestZipFileModule(t *testing.T) {
	if !oracleHasModule(t, "zipfile") {
		t.Skip("oracle has no zipfile module")
	}
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "a.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, item := range []struct {
		name string
		body string
		mode os.FileMode
	}{
		{"a.txt", "hello", 0600},
		{"dir/b.bin", "\x00\x01", 0644},
	} {
		h := &zip.FileHeader{Name: item.name, Method: zip.Deflate}
		h.SetMode(item.mode)
		h.Modified = time.Unix(1700000000, 0).UTC()
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "z.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE VIRTUAL TABLE z USING zipfile('" + zipPath + "')"); err != nil {
		t.Fatal(err)
	}
	q := "SELECT name,mode,mtime,sz,length(rawdata),length(data),hex(data),method FROM z ORDER BY name"
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(rowsText(collect(t, rows)))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(runSQLite(t, path, q+";"))
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
