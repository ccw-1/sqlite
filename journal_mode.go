package sqlite

import (
	"fmt"
	"os"
	"strings"
)

func (db *DB) setJournalMode(value string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "wal", "delete", "truncate", "persist", "memory":
	case "off":
		// The 3.54 reference build reports delete for OFF.
		mode = "delete"
	default:
		return "", fmt.Errorf("%w: journal_mode %s", ErrSyntax, value)
	}
	current := db.journalMode
	if current == "" {
		current = db.hdr.JournalMode()
	}
	if mode == current {
		return current, nil
	}
	if mode != "wal" && current != "wal" {
		db.journalMode = mode
		return mode, nil
	}
	if mode == "wal" {
		db.hdr.WriteVersion = 2
		db.hdr.ReadVersion = 2
		db.skipHeaderRefresh = true
		tx, err := db.Begin()
		if err != nil {
			return "", err
		}
		if _, err := tx.w.mutate(1); err != nil {
			tx.Rollback()
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		db.journalMode = "wal"
		db.hdr.WriteVersion = 2
		db.hdr.ReadVersion = 2
		return "wal", nil
	}
	// Leaving WAL: checkpoint first, then drop the log and rewrite page 1 as a
	// rollback journal header.
	if db.wal != nil {
		if err := db.Checkpoint(); err != nil {
			return "", err
		}
	}
	if db.wal != nil {
		db.wal.close()
		db.wal = nil
		db.walCheckpointed = nil
		removeWALIndexFile(db.path)
		if err := os.Remove(db.path + "-wal"); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	db.hdr.WriteVersion = 1
	db.hdr.ReadVersion = 1
	db.skipHeaderRefresh = true
	// This commit is the first one under the new mode, so it must finish its journal the
	// way that mode says. With the old mode still set it left the journal behind, and a
	// later open replayed it over a newer page 1.
	db.journalMode = mode
	tx, err := db.Begin()
	if err != nil {
		db.journalMode = current
		return "", err
	}
	if _, err := tx.w.mutate(1); err != nil {
		tx.Rollback()
		db.journalMode = current
		return "", err
	}
	if err := tx.Commit(); err != nil {
		db.journalMode = current
		return "", err
	}
	return mode, nil
}

func (db *DB) applyCacheSize(n int64) {
	db.cacheSize = n
	if db.cache == nil {
		return
	}
	var bytes int
	switch {
	case n > 0:
		bytes = int(n) * db.pageSize
	case n < 0:
		bytes = int(-n) * 1024
	default:
		bytes = defaultCacheBytes
	}
	if bytes < db.pageSize*8 {
		bytes = db.pageSize * 8
	}
	db.cache.setMaxBytes(bytes)
}
