package sqlite

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

func zipPathFromArgs(args string) (string, error) {
	if args == "" {
		return "", nil
	}
	e, err := parseExprText(args)
	if err != nil {
		return "", err
	}
	v, err := e.eval(0, nil)
	if err != nil {
		return "", err
	}
	if v.Kind == KindNull {
		return "", fmt.Errorf("%w: zipfile path is NULL", ErrConstraint)
	}
	return funcBytesText(v), nil
}

func zipFileRelation(args string) ([]string, [][]Value, error) {
	path, err := zipPathFromArgs(args)
	if err != nil {
		return nil, nil, err
	}
	names := []string{"name", "mode", "mtime", "sz", "rawdata", "data", "method"}
	zr, err := zip.OpenReader(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// SQLite creates the archive on the first write, so a table over
			// a path that does not exist yet starts empty.
			return names, nil, nil
		}
		return nil, nil, fmt.Errorf("zipfile %s: %w", path, err)
	}
	defer zr.Close()
	rows := make([][]Value, 0, len(zr.File))
	for _, f := range zr.File {
		raw, err := f.OpenRaw()
		if err != nil {
			return nil, nil, err
		}
		rawData, err := io.ReadAll(raw)
		if err != nil {
			return nil, nil, err
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, nil, err
		}
		mtime := int64(0)
		if !f.Modified.IsZero() {
			mtime = f.Modified.Unix()
		}
		mode := int64(f.Mode().Perm())
		switch {
		case f.Mode().IsDir():
			mode |= 0040000
		case f.Mode()&os.ModeSymlink != 0:
			mode |= 0120000
		default:
			mode |= 0100000
		}
		rows = append(rows, []Value{
			Text(f.Name),
			Int(mode),
			Int(mtime),
			Int(int64(f.UncompressedSize64)),
			Blob(rawData),
			Blob(data),
			Int(int64(f.Method)),
		})
	}
	return names, rows, nil
}
