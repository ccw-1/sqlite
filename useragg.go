package sqlite

import (
	"fmt"
	"strings"
	"sync"
)

// UserAggregate is a stateful aggregate function instance. Step receives the
// argument values for one row and Final returns the group result.
type UserAggregate interface {
	Step(args []Value) error
	Final() (Value, error)
}

// UserAggregateFactory creates a fresh aggregate state for each group.
type UserAggregateFactory func() UserAggregate

var (
	userAggMu    sync.RWMutex
	userAggNames = make(map[string]bool)
)

func userAggregateName(name string) bool {
	userAggMu.RLock()
	defer userAggMu.RUnlock()
	return userAggNames[foldName(name)]
}

// RegisterAggregate adds or replaces an aggregate function on this database.
// Aggregate arguments are currently limited to one; use -1 for a variadic
// single-argument aggregate.
func (db *DB) RegisterAggregate(name string, nArg int, factory UserAggregateFactory) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: empty aggregate name", ErrSyntax)
	}
	if nArg != 1 && nArg != -1 {
		return fmt.Errorf("%w: aggregate arity %d", ErrUnsupported, nArg)
	}
	if factory == nil {
		return fmt.Errorf("%w: nil aggregate factory", ErrSyntax)
	}
	db.funcMu.Lock()
	if db.userAggs == nil {
		db.userAggs = make(map[string]map[int]UserAggregateFactory)
	}
	key := foldName(name)
	m := db.userAggs[key]
	if m == nil {
		m = make(map[int]UserAggregateFactory)
		db.userAggs[key] = m
	}
	m[nArg] = factory
	db.funcMu.Unlock()
	userAggMu.Lock()
	userAggNames[key] = true
	userAggMu.Unlock()
	return nil
}

// UnregisterAggregate removes the aggregate for this database.
func (db *DB) UnregisterAggregate(name string) {
	db.funcMu.Lock()
	delete(db.userAggs, foldName(name))
	db.funcMu.Unlock()
}

func (db *DB) lookupAggregate(name string, nArg int) (UserAggregateFactory, bool) {
	db.funcMu.RLock()
	defer db.funcMu.RUnlock()
	m := db.userAggs[foldName(name)]
	if m == nil {
		return nil, false
	}
	if f := m[nArg]; f != nil {
		return f, true
	}
	f := m[-1]
	return f, f != nil
}

func (db *DB) hasAggregate(name string) bool {
	db.funcMu.RLock()
	defer db.funcMu.RUnlock()
	return db.userAggs[foldName(name)] != nil
}
