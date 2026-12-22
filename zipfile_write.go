package sqlite

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func zipDMLTarget(stmt string) (name string, start, end int, ok bool) {
	s := strings.TrimSpace(stmt)
	base := 0
	i := 0
	switch {
	case hasWordAt(s, 0, "INSERT"):
		i = skipSpace(s, len("INSERT"))
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			_, i, _ = scanName(s, i)
			i = skipSpace(s, i)
		}
		if !hasWordAt(s, i, "INTO") {
			return "", 0, 0, false
		}
		i = skipSpace(s, i+len("INTO"))
	case hasWordAt(s, 0, "UPDATE"):
		i = skipSpace(s, len("UPDATE"))
		if hasWordAt(s, i, "OR") {
			i = skipSpace(s, i+2)
			_, i, _ = scanName(s, i)
			i = skipSpace(s, i)
		}
	case hasWordAt(s, 0, "DELETE"):
		i = skipSpace(s, len("DELETE"))
		if !hasWordAt(s, i, "FROM") {
			return "", 0, 0, false
		}
		i = skipSpace(s, i+len("FROM"))
	default:
		return "", 0, 0, false
	}
	start = i
	first, next, err := scanName(s, i)
	if err != nil {
		return "", 0, 0, false
	}
	name = first
	end = next
	if next < len(s) && s[next] == '.' {
		second, next2, err := scanName(s, skipSpace(s, next+1))
		if err == nil {
			name = second
			end = next2
		}
	}
	return name, base + start, base + end, true
}

func (db *DB) zipfileTarget(stmt string) (*Table, bool) {
	name, _, _, ok := zipDMLTarget(stmt)
	if !ok {
		return nil, false
	}
	tab, err := db.tableLookup(name)
	if err != nil || !tab.Virtual || tab.Module != "zipfile" {
		return nil, false
	}
	return tab, true
}

func replaceZipTarget(stmt, repl string) string {
	_, start, end, ok := zipDMLTarget(stmt)
	if !ok {
		return stmt
	}
	return stmt[:start] + quoteIdent(repl) + stmt[end:]
}

func (db *DB) execZipfileDML(stmt string, tab *Table) (Result, error) {
	path, err := zipPathFromArgs(tab.ModuleArgs)
	if err != nil {
		return Result{}, err
	}
	entries, err := readZipEntries(path)
	if err != nil {
		return Result{}, err
	}
	tmp, err := db.ensureTemp()
	if err != nil {
		return Result{}, err
	}
	name := fmt.Sprintf("__zipfile_op_%d", time.Now().UnixNano())
	cols := "name TEXT, mode INT, mtime INT, sz INT, rawdata BLOB, data BLOB, method INT"
	if _, err := tmp.Exec("CREATE TABLE " + quoteIdent(name) + "(" + cols + ")"); err != nil {
		return Result{}, err
	}
	defer tmp.Exec("DROP TABLE " + quoteIdent(name))
	tx, err := tmp.Begin()
	if err != nil {
		return Result{}, err
	}
	for _, e := range entries {
		if _, err := tx.Insert(name, Text(e.name), Int(e.mode), Int(e.mtime), Int(int64(len(e.data))), Blob(nil), Blob(e.data), Int(int64(e.method))); err != nil {
			tx.Rollback()
			return Result{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	res, err := tmp.Exec(replaceZipTarget(stmt, name))
	if err != nil {
		return res, err
	}
	rows, err := tmp.Query("SELECT name,mode,mtime,data,method FROM " + quoteIdent(name))
	if err != nil {
		return res, err
	}
	var out []zipEntry
	for rows.Next() {
		v := rows.Values()
		if len(v) < 5 || v[0].Kind == KindNull {
			return res, fmt.Errorf("%w: zipfile entry needs a name", ErrConstraint)
		}
		e := zipEntry{name: v[0].Text(EncUTF8)}
		if v[1].Kind == KindInt {
			e.mode = v[1].Int
		}
		if v[2].Kind == KindInt {
			e.mtime = v[2].Int
		}
		if v[3].Kind == KindBlob || v[3].Kind == KindText {
			e.data = append([]byte(nil), v[3].Bytes...)
		}
		if v[4].Kind == KindInt {
			e.method = uint16(v[4].Int)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, err
	}
	rows.Close()
	if err := writeZipEntries(path, out); err != nil {
		return res, err
	}
	return res, nil
}

type zipEntry struct {
	name   string
	mode   int64
	mtime  int64
	method uint16
	data   []byte
}

func readZipEntries(path string) ([]zipEntry, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer zr.Close()
	out := make([]zipEntry, 0, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		mtime := int64(0)
		if !f.Modified.IsZero() {
			mtime = f.Modified.Unix()
		}
		mode := int64(f.Mode().Perm()) | 0100000
		if f.Mode().IsDir() {
			mode = int64(f.Mode().Perm()) | 0040000
		}
		out = append(out, zipEntry{name: f.Name, mode: mode, mtime: mtime, method: f.Method, data: data})
	}
	return out, nil
}

func writeZipEntries(path string, entries []zipEntry) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".zipfile-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	zw := zip.NewWriter(tmp)
	for _, e := range entries {
		method := e.method
		if method != zip.Store && method != zip.Deflate {
			method = zip.Deflate
		}
		h := &zip.FileHeader{Name: e.name, Method: method}
		if strings.HasSuffix(e.name, "/") {
			h.SetMode(os.ModeDir | os.FileMode(e.mode&0777))
		} else {
			h.SetMode(os.FileMode(e.mode & 0777))
		}
		if e.mtime != 0 {
			h.Modified = time.Unix(e.mtime, 0)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			zw.Close()
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if _, err := w.Write(e.data); err != nil {
			zw.Close()
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
	}
	if err := zw.Close(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
		_ = os.Remove(path + suffix)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
