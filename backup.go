package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
)

// BackupTo writes a consistent SQL copy of the database to path. The target is
// overwritten atomically when the copy succeeds.
func (db *DB) BackupTo(path string) error {
	if db.sqlTx != nil {
		return fmt.Errorf("%w: cannot back up from within a transaction", ErrBusy)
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
		return fmt.Errorf("%w: backup target is the source database", ErrExists)
	}
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".sqlite-backup-*")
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
	for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
		if err := os.Remove(dst + suffix); err != nil && !os.IsNotExist(err) {
			os.Remove(tmpName)
			return err
		}
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
