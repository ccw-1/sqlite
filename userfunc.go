package sqlite

import (
	"fmt"
	"strings"
)

// UserFunction is a scalar SQL function implemented by the caller. nArg -1
// registers a variadic function.
type UserFunction func(args []Value) (Value, error)

// RegisterFunction adds or replaces a scalar SQL function on this database.
// A negative nArg registers a variadic function.
func (db *DB) RegisterFunction(name string, nArg int, fn UserFunction) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: empty function name", ErrSyntax)
	}
	if nArg < -1 {
		return fmt.Errorf("%w: function arity %d", ErrSyntax, nArg)
	}
	if fn == nil {
		return fmt.Errorf("%w: nil function", ErrSyntax)
	}
	db.funcMu.Lock()
	defer db.funcMu.Unlock()
	if db.userFuncs == nil {
		db.userFuncs = make(map[string]map[int]UserFunction)
	}
	key := foldName(name)
	m := db.userFuncs[key]
	if m == nil {
		m = make(map[int]UserFunction)
		db.userFuncs[key] = m
	}
	m[nArg] = fn
	return nil
}

// UnregisterFunction removes the function registered for this arity.
func (db *DB) UnregisterFunction(name string, nArg int) {
	db.funcMu.Lock()
	defer db.funcMu.Unlock()
	key := foldName(name)
	if m := db.userFuncs[key]; m != nil {
		delete(m, nArg)
		if len(m) == 0 {
			delete(db.userFuncs, key)
		}
	}
}

func (db *DB) lookupFunction(name string, nArg int) (UserFunction, bool, bool) {
	db.funcMu.RLock()
	defer db.funcMu.RUnlock()
	m := db.userFuncs[foldName(name)]
	if m == nil {
		return nil, false, false
	}
	if fn := m[nArg]; fn != nil {
		return fn, true, false
	}
	if fn := m[-1]; fn != nil {
		return fn, true, false
	}
	return nil, false, true
}
