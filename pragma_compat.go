package sqlite

import "strings"

var pragmaIntDefaults = map[string]int64{
	"analysis_limit":            0,
	"automatic_index":           1,
	"cache_spill":               483,
	"case_sensitive_like":       0,
	"cell_size_check":           0,
	"checkpoint_fullfsync":      0,
	"count_changes":             0,
	"default_cache_size":        -2000,
	"defer_foreign_keys":        0,
	"empty_result_callbacks":    0,
	"full_column_names":         0,
	"fullfsync":                 0,
	"hard_heap_limit":           0,
	"ignore_check_constraints":  0,
	"legacy_alter_table":        0,
	"read_uncommitted":          0,
	"reverse_unordered_selects": 0,
	"short_column_names":        1,
	"soft_heap_limit":           0,
	"threads":                   0,
}

// setPragmaDirect stores a connection pragma value that the engine sets itself.
func (db *DB) setPragmaDirect(name string, n int64) {
	db.pragmaMu.Lock()
	if db.pragmaValues == nil {
		db.pragmaValues = make(map[string]int64)
	}
	db.pragmaValues[name] = n
	db.pragmaMu.Unlock()
}

// pragmaIntValue reads a connection pragma. The map is guarded because a statement
// reads several pragma values while another goroutine may set one, and a concurrent
// map read and write panics in Go.
func (db *DB) pragmaIntValue(name string) int64 {
	name = strings.ToLower(name)
	db.pragmaMu.Lock()
	v, ok := db.pragmaValues[name]
	db.pragmaMu.Unlock()
	if ok {
		return v
	}
	return pragmaIntDefaults[name]
}

func (db *DB) setPragmaIntValue(name, value string) (bool, error) {
	name = strings.ToLower(name)
	if _, ok := pragmaIntDefaults[name]; !ok {
		return false, nil
	}
	n, ok := pragmaBoolValue(value)
	if !ok {
		var err error
		n, err = pragmaInt(value)
		if err != nil {
			return true, err
		}
	}
	db.pragmaMu.Lock()
	if db.pragmaValues == nil {
		db.pragmaValues = make(map[string]int64)
	}
	db.pragmaValues[name] = n
	db.pragmaMu.Unlock()
	return true, nil
}
