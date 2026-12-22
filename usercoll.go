package sqlite

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

type userCollation struct {
	mu    sync.Mutex
	cmp   func(string, string) int
	canon []string
}

var (
	userCollMu sync.RWMutex
	userColls  = make(map[string]*userCollation)
)

// RegisterCollation adds a text collation to the process. The comparison
// function must return negative, zero or positive for less, equal or greater.
func (db *DB) RegisterCollation(name string, cmp func(string, string) int) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: empty collation name", ErrSyntax)
	}
	if cmp == nil {
		return fmt.Errorf("%w: nil collation function", ErrSyntax)
	}
	userCollMu.Lock()
	userColls[foldName(name)] = &userCollation{cmp: cmp}
	userCollMu.Unlock()
	return nil
}

// UnregisterCollation removes a process-wide collation.
func (db *DB) UnregisterCollation(name string) {
	userCollMu.Lock()
	delete(userColls, foldName(name))
	userCollMu.Unlock()
}

func lookupUserCollation(name string) *userCollation {
	userCollMu.RLock()
	defer userCollMu.RUnlock()
	return userColls[foldName(name)]
}

func userCollationNames() []string {
	userCollMu.RLock()
	defer userCollMu.RUnlock()
	out := make([]string, 0, len(userColls))
	for name := range userColls {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func userCollationCompare(name, a, b string) (int, bool) {
	c := lookupUserCollation(name)
	if c == nil {
		return 0, false
	}
	return c.cmp(a, b), true
}

func userCollationCanonical(name, s string) string {
	c := lookupUserCollation(name)
	if c == nil {
		return s
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.canon {
		if c.cmp(x, s) == 0 {
			return x
		}
	}
	c.canon = append(c.canon, s)
	return s
}
