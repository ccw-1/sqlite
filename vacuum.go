package sqlite

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// VacuumInto writes a compacted copy of the database to path. The source
// database is unchanged. The destination must not already exist.
func (db *DB) VacuumInto(path string) error {
	if db.sqlTx != nil {
		return fmt.Errorf("%w: cannot VACUUM from within a transaction", ErrBusy)
	}
	src, err := filepath.Abs(db.path)
	if err != nil {
		src = db.path
	}
	dst, err := filepath.Abs(path)
	if err != nil {
		dst = path
	}
	if src == dst {
		return fmt.Errorf("%w: output file is the source database", ErrExists)
	}
	if _, err := os.Stat(dst); err == nil {
		return ErrExists
	} else if !os.IsNotExist(err) {
		return err
	}
	var buf bytes.Buffer
	if err := db.Dump(&buf, nil); err != nil {
		return err
	}
	script := stripVacuumScript(buf.String())
	// The header properties a dump does not carry are written explicitly: SQLite
	// keeps the reserved bytes, the journal mode and the two version fields, and a
	// VACUUM that reset them silently lost data the application had stored.
	out, err := Create(dst, Options{PageSize: db.pageSize, Reserved: db.hdr.Reserved, WAL: db.hdr.WriteVersion == 2})
	if err != nil {
		return err
	}
	if hdr := db.hdr; hdr.UserVersion != 0 || hdr.ApplicationID != 0 {
		script = fmt.Sprintf("PRAGMA user_version=%d;\nPRAGMA application_id=%d;\n%s",
			hdr.UserVersion, hdr.ApplicationID, script)
	}
	_, execErr := out.Exec(script)
	if execErr == nil && out.hdr.WriteVersion == 2 {
		// The copy wrote through its log, and the log does not follow the rename, so
		// every page must reach the main file. Leaving and re-entering write-ahead
		// log mode does that with an empty log, because a checkpoint can report busy.
		if _, err := out.Exec("PRAGMA journal_mode=delete"); err != nil {
			execErr = err
		} else if _, err := out.Exec("PRAGMA journal_mode=wal"); err != nil {
			execErr = err
		}
	}
	closeErr := out.Close()
	if execErr != nil {
		os.Remove(dst)
		return execErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return closeErr
	}
	return nil
}

func stripVacuumScript(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "BEGIN TRANSACTION;" || t == "COMMIT;" || t == "BEGIN;" {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func parseVacuumInto(stmt string) (string, bool, error) {
	s := strings.TrimSpace(stmt)
	if !hasWordAt(s, 0, "VACUUM") {
		return "", false, nil
	}
	i := skipSpace(s, len("VACUUM"))
	if i >= len(s) {
		return "", false, nil
	}
	if !hasWordAt(s, i, "INTO") {
		return "", false, nil
	}
	i = skipSpace(s, i+len("INTO"))
	v, n, err := parseLiteral(s[i:])
	if err != nil || v.Kind != KindText {
		return "", true, fmt.Errorf("%w: VACUUM INTO needs a string path", ErrSyntax)
	}
	if strings.TrimSpace(s[i+n:]) != "" {
		return "", true, fmt.Errorf("%w: trailing tokens after VACUUM INTO", ErrSyntax)
	}
	return string(v.Bytes), true, nil
}

// Vacuum rewrites the database file through a compacted copy, then reopens it.
// The destination is a sibling temporary file so the rename stays on one file
// system.
func (db *DB) Vacuum() error {
	if db.sqlTx != nil {
		return fmt.Errorf("%w: cannot VACUUM from within a transaction", ErrBusy)
	}
	if db.checkpointGate && db.pathLock.hasSnapshots() {
		return fmt.Errorf("%w: a reader is using the database", ErrBusy)
	}
	// A streamed result set pins a page generation, and its page numbers describe this file:
	// the rebuild below renumbers every page, so it waits for those readers to finish.
	if db.gens != nil && db.gens.pinned() > 0 {
		return fmt.Errorf("%w: a reader is using the database", ErrBusy)
	}
	dir := filepath.Dir(db.path)
	tmp, err := os.CreateTemp(dir, ".sqlite-vacuum-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	os.Remove(tmpName)
	if err := db.VacuumInto(tmpName); err != nil {
		os.Remove(tmpName)
		return err
	}
	// Closing the handle closes the attached databases and the temp database too, and
	// removes the files it created for them, so their paths are recorded first and the
	// files are kept: each is reopened after the new file is in place.
	type attachment struct {
		alias string
		path  string
		temp  bool
	}
	var attachments []attachment
	for _, alias := range db.attachedOrder {
		ad := db.attached[foldName(alias)]
		if ad == nil || ad.path == "" {
			continue
		}
		_, temp := db.attachedTemp[foldName(alias)]
		attachments = append(attachments, attachment{alias: alias, path: ad.path, temp: temp})
	}
	// Keep the files: Close removes the ones it created for a temp database and for a
	// :memory: attachment.
	tempPath := db.tempPath
	if db.temp != nil {
		_ = db.temp.Close()
	}
	db.temp, db.tempPath = nil, ""
	db.attachedTemp = nil
	if err := db.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		_ = os.Remove(db.path + suffix)
	}
	if err := os.Rename(tmpName, db.path); err != nil {
		os.Remove(tmpName)
		return err
	}
	fresh, err := Open(db.path)
	if err != nil {
		return err
	}
	db.adopt(fresh)
	db.attachedOrder = nil
	for _, a := range attachments {
		if err := db.Attach(a.path, a.alias); err != nil {
			return err
		}
		if a.temp {
			// It was ATTACHed as :memory:, so tell Close to remove its file again.
			if db.attachedTemp == nil {
				db.attachedTemp = make(map[string]string)
			}
			db.attachedTemp[foldName(a.alias)] = a.path
		}
	}
	if tempPath != "" {
		tmp, err := Open(tempPath)
		if err != nil {
			return err
		}
		tmp.isTemp = true
		db.temp, db.tempPath = tmp, tempPath
	}
	return nil
}

func (db *DB) adopt(fresh *DB) {
	db.path = fresh.path
	db.r = fresh.r
	db.closer = fresh.closer
	db.f = fresh.f
	db.writable = fresh.writable
	db.size = fresh.size
	db.hdr = fresh.hdr
	db.pageSize = fresh.pageSize
	db.usable = fresh.usable
	db.filePages = fresh.filePages
	db.wal = fresh.wal
	db.cache = fresh.cache
	// The file was rebuilt, so the page images of every earlier generation describe a
	// different file: a scan pinned before the vacuum would read stale pages for page
	// numbers the rebuild reused, which shows up as a broken overflow chain. The fresh
	// handle's store is the one to keep.
	db.gens = fresh.gens
	db.pathLock = fresh.pathLock
	db.lockKey = fresh.lockKey
	db.walAutoCheckpoint = fresh.walAutoCheckpoint
	db.groupSpillGroups = fresh.groupSpillGroups
	db.recursiveTriggers = fresh.recursiveTriggers
	db.cacheSize = fresh.cacheSize
	db.synchronous = fresh.synchronous
	db.tempStore = fresh.tempStore
	db.busyTimeout = fresh.busyTimeout
	db.foreignKeys = fresh.foreignKeys
	db.mmapSize = fresh.mmapSize
	db.journalSizeLimit = fresh.journalSizeLimit
	db.lockingMode = fresh.lockingMode
	db.maxPageCount = fresh.maxPageCount
	db.stmtCache = fresh.stmtCache
	db.tx = fresh.tx
	db.sqlTx = fresh.sqlTx
}
