package sqlite

import (
	"fmt"
	"io"
	"math"
)

// rowidRangeSpec is a bounding range on a table's rowid, derived from the
// WHERE clause. The full predicate is always re-checked, so the range only has
// to be a superset of the matching rows.
type rowidRangeSpec struct {
	hasLo, hasHi bool
	lo, hi       int64
	loInc, hiInc bool
	// in marks a rowid IN list. C reports it as an equality probe even when
	// the list has several values.
	in bool
}

func (r rowidRangeSpec) empty() bool {
	if r.hasLo && r.hasHi {
		if r.lo > r.hi {
			return true
		}
		return r.lo == r.hi && (!r.loInc || !r.hiInc)
	}
	return false
}

// rowidBounds extracts a rowid range from a WHERE clause. Terms that are not
// comparisons on the rowid are ignored, which keeps the range a superset.
func rowidBounds(tab *Table, where qexpr) (rowidRangeSpec, bool) {
	if where == nil || tab == nil || tab.WithoutRowid {
		return rowidRangeSpec{}, false
	}
	return rowidBoundsTerms(tab, andTerms(where))
}

// rowidBoundsTerms is rowidBounds over an already split term list, so a cached
// plan does not split the WHERE on every execution.
func rowidBoundsTerms(tab *Table, terms []qexpr) (rowidRangeSpec, bool) {
	var r rowidRangeSpec
	if len(terms) == 0 || tab == nil || tab.WithoutRowid {
		return r, false
	}
	found := false
	for _, term := range terms {
		if !rowidTermBounds(tab, term, &r) {
			continue
		}
		found = true
	}
	return r, found
}

func (r *rowidRangeSpec) applyLo(v int64, inc bool) {
	if !r.hasLo || v > r.lo || v == r.lo && !inc {
		r.hasLo, r.lo, r.loInc = true, v, inc
	}
}

func (r *rowidRangeSpec) applyHi(v int64, inc bool) {
	if !r.hasHi || v < r.hi || v == r.hi && !inc {
		r.hasHi, r.hi, r.hiInc = true, v, inc
	}
}

// isRowidRef reports whether e names the rowid of tab.
func isRowidRef(tab *Table, e qexpr) bool {
	c, ok := e.(*qcol)
	if !ok {
		return false
	}
	if c.idx == -1 {
		return true
	}
	if tab.RowidAlias >= 0 && c.idx == tab.RowidAlias {
		return true
	}
	return false
}

// rowidFromValue converts a value to a rowid bound. It is rowidConstant without the
// expression: a caller that has the value already, or knows the expression holds no
// column reference, does not need the check.
func rowidFromValue(v Value) (int64, bool) {
	if v.Kind == KindNull {
		return 0, false
	}
	v = applyAffinityValue(v, affInteger)
	switch v.Kind {
	case KindInt:
		return v.Int, true
	case KindFloat:
		if v.Float != math.Trunc(v.Float) || v.Float < math.MinInt64 || v.Float > math.MaxInt64 {
			return 0, false
		}
		return int64(v.Float), true
	}
	n, err := valueInt(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

// rowidConstant converts a constant expression to a rowid bound.
func rowidConstant(e qexpr) (int64, bool) {
	v, ok := constantValue(e)
	if !ok {
		return 0, false
	}
	return rowidFromValue(v)
}

// rowidTermBounds folds one AND term into r. It reports whether the term was a
// usable rowid bound.
func rowidTermBounds(tab *Table, term qexpr, r *rowidRangeSpec) bool {
	switch x := term.(type) {
	case *qbin:
		op := x.op
		col, val := x.left, x.right
		if !isRowidRef(tab, col) {
			if isRowidRef(tab, x.right) {
				col, val = x.right, x.left
				switch op {
				case "<":
					op = ">"
				case "<=":
					op = ">="
				case ">":
					op = "<"
				case ">=":
					op = "<="
				}
			} else {
				return false
			}
		}
		n, ok := rowidConstant(val)
		if !ok {
			return false
		}
		switch op {
		case "=", "==":
			r.applyLo(n, true)
			r.applyHi(n, true)
		case ">":
			r.applyLo(n, false)
		case ">=":
			r.applyLo(n, true)
		case "<":
			r.applyHi(n, false)
		case "<=":
			r.applyHi(n, true)
		default:
			return false
		}
		return true
	case *qbetween:
		if !isRowidRef(tab, x.left) {
			return false
		}
		lo, ok1 := rowidConstant(x.lo)
		hi, ok2 := rowidConstant(x.hi)
		if !ok1 || !ok2 {
			return false
		}
		if x.not {
			return false
		}
		r.applyLo(lo, true)
		r.applyHi(hi, true)
		return true
	case *inExpr:
		if x.not || !isRowidRef(tab, x.left) || len(x.list) == 0 {
			return false
		}
		lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
		for _, item := range x.list {
			n, ok := rowidConstant(item)
			if !ok {
				return false
			}
			if n < lo {
				lo = n
			}
			if n > hi {
				hi = n
			}
		}
		r.applyLo(lo, true)
		r.applyHi(hi, true)
		r.in = true
		return true
	}
	return false
}

// scanRowidRange walks the rows of tab inside the range.
func (db *DB) scanRowidRange(tab *Table, r rowidRangeSpec, fn func(rowid int64, vals []Value) error) error {
	if tab.RootPage == 0 || r.empty() {
		return nil
	}
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return err
	}
	atFirst := false
	if r.hasLo {
		if err := cur.SeekRowid(r.lo); err != nil {
			return err
		}
		atFirst = true
	}
	for {
		rowid, payload, err := cur.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if atFirst && rowid == r.lo && !r.loInc {
			continue
		}
		atFirst = false
		if r.hasHi && (rowid > r.hi || rowid == r.hi && !r.hiInc) {
			return nil
		}
		stored, err := DecodeRecord(payload)
		if err != nil {
			return fmt.Errorf("%s: rowid %d: %w", tab.Name, rowid, err)
		}
		vals, err := tableValuesFromStored(tab, rowid, stored)
		if err != nil {
			return err
		}
		if err := fn(rowid, vals); err != nil {
			return err
		}
	}
}

// scanRowidRangeReverse walks a rowid range from its largest rowid downwards.
// It starts at the end of the table and stops below the lower bound, so a
// descending order needs no sorter.
func (db *DB) scanRowidRangeReverse(tab *Table, r rowidRangeSpec, fn func(rowid int64, vals []Value) error) error {
	if tab.RootPage == 0 || r.empty() {
		return nil
	}
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return err
	}
	cur.rev = true
	for {
		rowid, payload, err := cur.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if r.hasLo && (rowid < r.lo || rowid == r.lo && !r.loInc) {
			return nil
		}
		if r.hasHi && (rowid > r.hi || rowid == r.hi && !r.hiInc) {
			continue
		}
		stored, err := DecodeRecord(payload)
		if err != nil {
			return fmt.Errorf("%s: rowid %d: %w", tab.Name, rowid, err)
		}
		vals, err := tableValuesFromStored(tab, rowid, stored)
		if err != nil {
			return err
		}
		if err := fn(rowid, vals); err != nil {
			return err
		}
	}
}
