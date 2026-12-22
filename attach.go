package sqlite

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Attach opens another database file for cross-database queries and writes.
// `:memory:` and `file::memory:` create a private temporary database.
func (db *DB) Attach(path, name string) error {
	if name == "" || strings.EqualFold(name, "main") || strings.EqualFold(name, "temp") {
		return fmt.Errorf("%w: attached database name %q", ErrSyntax, name)
	}
	if db.attached == nil {
		db.attached = make(map[string]*DB)
	}
	key := foldName(name)
	if _, ok := db.attached[key]; ok {
		return fmt.Errorf("%w: database %s is already attached", ErrExists, name)
	}
	// A "file:" URI carries options: mode=ro|rw|rwc, cache=..., immutable=1.
	uri, err := parseAttachURI(path)
	if err != nil {
		return err
	}
	path = uri.path
	tempPath := ""
	if path == "" || path == ":memory:" {
		f, err := os.CreateTemp(db.tempStoreDir, "sqlite-mem-*.db")
		if err != nil {
			return err
		}
		tempPath = f.Name()
		f.Close()
		os.Remove(tempPath)
		path = tempPath
	}
	var ad *DB
	if tempPath != "" {
		ad, err = Create(path, Options{})
	} else if uri.readOnly {
		ad, err = OpenReadOnly(path)
	} else if uri.mustExist {
		ad, err = Open(path)
	} else {
		ad, err = Open(path)
		if err != nil && errors.Is(err, os.ErrNotExist) {
			ad, err = Create(path, Options{})
		}
	}
	if err != nil {
		if tempPath != "" {
			os.Remove(tempPath)
		}
		return err
	}
	if tempPath != "" {
		if db.attachedTemp == nil {
			db.attachedTemp = make(map[string]string)
		}
		db.attachedTemp[key] = tempPath
	}
	ad.attachedAlias = name
	db.attached[key] = ad
	db.attachedOrder = append(db.attachedOrder, name)
	return nil
}

// attachURI is the parsed form of an ATTACH target.
type attachURI struct {
	path      string
	readOnly  bool
	mustExist bool
}

// parseAttachURI splits a "file:" URI into a path and its options. A plain path
// is returned unchanged, so an ordinary ATTACH behaves as before.
func parseAttachURI(spec string) (attachURI, error) {
	out := attachURI{path: spec}
	if !strings.HasPrefix(spec, "file:") {
		return out, nil
	}
	rest := strings.TrimPrefix(spec, "file:")
	// A bare "file::memory:" names a private database, which Attach handles.
	if rest == ":memory:" || strings.HasPrefix(rest, ":memory:?") {
		out.path = ":memory:"
		return out, nil
	}
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		out.path = rest[:i]
		for _, opt := range strings.Split(rest[i+1:], "&") {
			if opt == "" {
				continue
			}
			name, value := opt, ""
			if j := strings.IndexByte(opt, '='); j >= 0 {
				name, value = opt[:j], opt[j+1:]
			}
			switch strings.ToLower(name) {
			case "mode":
				switch strings.ToLower(value) {
				case "ro":
					out.readOnly = true
				case "rw":
					out.mustExist = true
				case "rwc", "":
					// The default: create the file when it is missing.
				default:
					return out, fmt.Errorf("%w: unknown mode %q", ErrSyntax, value)
				}
			case "immutable":
				if strings.EqualFold(value, "1") || strings.EqualFold(value, "true") {
					out.readOnly = true
				}
			case "cache", "vfs":
				// Accepted and ignored: there is no shared cache and one VFS.
			default:
				return out, fmt.Errorf("%w: unknown URI parameter %q", ErrSyntax, name)
			}
		}
		return out, nil
	}
	out.path = rest
	return out, nil
}

// Detach closes a database opened by Attach.
func (db *DB) Detach(name string) error {
	key := foldName(name)
	ad, ok := db.attached[key]
	if !ok {
		return fmt.Errorf("%w: no such database: %s", ErrNoTable, name)
	}
	if db.attachedTx(ad) != nil {
		return fmt.Errorf("%w: attached database has a pending transaction", ErrBusy)
	}
	delete(db.attached, key)
	tempPath := db.attachedTemp[key]
	delete(db.attachedTemp, key)
	for i, n := range db.attachedOrder {
		if foldName(n) == key {
			db.attachedOrder = append(db.attachedOrder[:i], db.attachedOrder[i+1:]...)
			break
		}
	}
	err := ad.Close()
	if tempPath != "" {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
			os.Remove(tempPath + suffix)
		}
	}
	return err
}

func parseAttach(stmt string) (path, name string, ok bool, err error) {
	s := strings.TrimSpace(stmt)
	if !hasWordAt(s, 0, "ATTACH") {
		return "", "", false, nil
	}
	i := skipSpace(s, len("ATTACH"))
	if hasWordAt(s, i, "DATABASE") {
		i = skipSpace(s, i+len("DATABASE"))
	}
	v, n, err := parseLiteral(s[i:])
	if err != nil || v.Kind != KindText {
		return "", "", true, fmt.Errorf("%w: ATTACH needs a string path", ErrSyntax)
	}
	i = skipSpace(s, i+n)
	if !hasWordAt(s, i, "AS") {
		return "", "", true, fmt.Errorf("%w: expected AS in ATTACH", ErrSyntax)
	}
	name, _, err = scanName(s, skipSpace(s, i+2))
	if err != nil {
		return "", "", true, err
	}
	return string(v.Bytes), name, true, nil
}

func parseDetach(stmt string) (string, bool, error) {
	s := strings.TrimSpace(stmt)
	if !hasWordAt(s, 0, "DETACH") {
		return "", false, nil
	}
	name, _, err := scanName(s, skipSpace(s, len("DETACH")))
	if err != nil {
		return "", true, err
	}
	return name, true, nil
}
