package sqlite

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type twoPCFile struct {
	Dest   string `json:"dest"`
	Backup string `json:"backup"`
}

type twoPCState struct {
	MainCounter uint32      `json:"main_counter"`
	Files       []twoPCFile `json:"files"`
}

func (db *DB) twoPCMarker() string { return db.path + ".attached-2pc" }

func (db *DB) prepareAttached2PC() error {
	if len(db.attachedTxs) == 0 {
		return nil
	}
	state := twoPCState{MainCounter: db.hdr.FileChangeCounter}
	for ad := range db.attachedTxs {
		for _, suffix := range []string{"", "-wal", "-journal", "-shm"} {
			src := ad.path + suffix
			if _, err := os.Stat(src); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				db.cleanup2PC(state)
				return err
			}
			backup := src + ".attached-2pc"
			if err := copyFileBytes(src, backup); err != nil {
				db.cleanup2PC(state)
				return err
			}
			state.Files = append(state.Files, twoPCFile{Dest: src, Backup: backup})
		}
	}
	body, err := json.Marshal(state)
	if err != nil {
		db.cleanup2PC(state)
		return err
	}
	tmp := db.twoPCMarker() + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		db.cleanup2PC(state)
		return err
	}
	if f, err := os.Open(tmp); err == nil {
		_ = f.Sync()
		f.Close()
	}
	if err := os.Rename(tmp, db.twoPCMarker()); err != nil {
		os.Remove(tmp)
		db.cleanup2PC(state)
		return err
	}
	return nil
}

func (db *DB) cleanup2PC(state twoPCState) {
	for _, f := range state.Files {
		_ = os.Remove(f.Backup)
	}
	_ = os.Remove(db.twoPCMarker())
}

func (db *DB) finishAttached2PC() {
	body, err := os.ReadFile(db.twoPCMarker())
	if err != nil {
		return
	}
	var state twoPCState
	if json.Unmarshal(body, &state) == nil {
		db.cleanup2PC(state)
		return
	}
	_ = os.Remove(db.twoPCMarker())
}

func (db *DB) recoverAttached2PC() error {
	body, err := os.ReadFile(db.twoPCMarker())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var state twoPCState
	if err := json.Unmarshal(body, &state); err != nil {
		return fmt.Errorf("%w: attached 2PC journal", ErrCorrupt)
	}
	if db.hdr.FileChangeCounter == state.MainCounter {
		for _, f := range state.Files {
			if err := copyFileBytes(f.Backup, f.Dest); err != nil {
				return err
			}
		}
	}
	for _, f := range state.Files {
		_ = os.Remove(f.Backup)
	}
	return os.Remove(db.twoPCMarker())
}

func copyFileBytes(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

var _ = filepath.Base
