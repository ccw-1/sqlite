package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecureDeleteBehavior(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sd.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INT, a TEXT)"); err != nil {
		t.Fatal(err)
	}
	m1 := "UNIQUE-SECRET-MARKER-ONE-" + strings.Repeat("a", 800)
	for i := 0; i < 100; i++ {
		body := fmt.Sprintf("row-%03d-%s", i, strings.Repeat("x", 850))
		if i == 50 {
			body = m1
		}
		if _, err := db.ExecArgs("INSERT INTO t VALUES (?,?)", i, body); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DELETE FROM t WHERE id=50"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "UNIQUE-SECRET-MARKER-ONE") {
		t.Fatal("secure_delete=OFF should leave deleted payload in the file")
	}
	if _, err := db.Exec("PRAGMA secure_delete=ON"); err != nil {
		t.Fatal(err)
	}
	m2 := "UNIQUE-SECRET-MARKER-TWO-" + strings.Repeat("b", 800)
	if _, err := db.ExecArgs("INSERT INTO t VALUES (50,?)", m2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t WHERE id=50"); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "UNIQUE-SECRET-MARKER-TWO") {
		t.Fatal("secure_delete=ON should zero the deleted payload")
	}
}
