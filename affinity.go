package sqlite

import (
	"math"
	"strconv"
	"strings"
)

// Column affinity and the conversions SQLite applies when comparing values.
//
// SQLite gives a declared column a type affinity and applies that affinity to
// the other operand of a comparison before comparing. Without it
// `WHERE int_col = '12'` never matches, because an integer never equals text.

type affinity int

const (
	affNone affinity = iota
	affBlob
	affText
	affNumeric
	affInteger
	affReal
)

// columnAffinity is affinityOfType cached on the column. A table is immutable once
// loaded, so the declared type's affinity never changes, and an insert no longer
// scans the type text per value.
func columnAffinity(c *Column) affinity {
	if c.affinitySet {
		return c.affinity
	}
	return affinityOfType(c.Type)
}

// affinityOfType applies SQLite's affinity rules to a declared column type.
// The checks fold ASCII in place, which keeps this hot path allocation free.
func affinityOfType(decl string) affinity {
	if decl == "" {
		return affBlob
	}
	switch {
	case containsFold(decl, "INT"):
		return affInteger
	case containsFold(decl, "CHAR"), containsFold(decl, "CLOB"), containsFold(decl, "TEXT"):
		return affText
	case containsFold(decl, "BLOB"):
		return affBlob
	case containsFold(decl, "REAL"), containsFold(decl, "FLOA"), containsFold(decl, "DOUB"):
		return affReal
	}
	return affNumeric
}

// containsFold reports whether s contains pat (upper case ASCII) when both are
// compared without regard to ASCII case.
func containsFold(s, pat string) bool {
	if len(pat) == 0 {
		return true
	}
	for i := 0; i+len(pat) <= len(s); i++ {
		j := 0
		for ; j < len(pat); j++ {
			c := s[i+j]
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			if c != pat[j] {
				break
			}
		}
		if j == len(pat) {
			return true
		}
	}
	return false
}

// affinityOfCast maps a CAST target to the affinity it gives the expression.
func affinityOfCast(k castKind) affinity {
	switch k {
	case castInteger:
		return affInteger
	case castReal:
		return affReal
	case castText:
		return affText
	case castBlob:
		return affBlob
	}
	return affNumeric
}

// exprAffinity reports the affinity an expression contributes to a comparison.
// Only columns, CAST and COLLATE carry one; constants and other expressions
// have none.
func exprAffinity(e qexpr, ts []joinTable) affinity {
	switch x := e.(type) {
	case *qcol:
		if x.idx == -1 {
			return affInteger
		}
		if x.table == "" {
			for i := range ts {
				jt := &ts[i]
				pos := x.idx - jt.offset
				if jt.tab != nil && pos >= 0 && pos < len(jt.tab.Columns) {
					return affinityOfType(jt.tab.Columns[pos].Type)
				}
			}
			return affNone
		}
		jt := findJoinTable(ts, x.table)
		if jt == nil || jt.tab == nil {
			return affNone
		}
		pos := x.idx - jt.offset
		if pos < 0 || pos >= len(jt.tab.Columns) {
			return affNone
		}
		return affinityOfType(jt.tab.Columns[pos].Type)
	case *qcast:
		return affinityOfCast(x.typ)
	case *qcollate:
		return exprAffinity(x.e, ts)
	}
	return affNone
}

// comparisonAffinity is SQLite's rule for combining two operand affinities.
func comparisonAffinity(a, b affinity) affinity {
	if a != affNone && b != affNone {
		if a >= affNumeric || b >= affNumeric {
			return affNumeric
		}
		return affNone
	}
	if a != affNone {
		return a
	}
	return b
}

// applyAffinityValue converts a value to the comparison affinity. Text that is
// not a well formed number is left alone, unlike CAST.
func applyAffinityValue(v Value, a affinity) Value {
	if v.Kind == KindNull {
		return v
	}
	switch a {
	case affText:
		if v.Kind == KindInt || v.Kind == KindFloat {
			return Text(castTextValue(v))
		}
		return v
	case affBlob, affNone:
		return v
	}
	// Numeric, integer or real affinity.
	if v.Kind == KindText {
		s := string(v.Bytes)
		if n, ok := affinityInteger(s); ok {
			v = Int(n)
		} else if f, ok := affinityReal(s); ok {
			v = Float(f)
		} else {
			return v
		}
	} else if v.Kind == KindBlob {
		return v
	}
	if a == affReal {
		if v.Kind == KindInt {
			return Float(float64(v.Int))
		}
		return v
	}
	// NUMERIC and INTEGER turn a losslessly integral real into an integer, so
	// the comparison sees the same value an integer column stores.
	if v.Kind == KindFloat {
		f := v.Float
		if f == math.Trunc(f) && f >= math.MinInt64 && f < math.MaxInt64 {
			return Int(int64(f))
		}
	}
	return v
}

func trimNumeric(s string) string {
	return strings.Trim(s, " \t\n\v\f\r")
}

// affinityInteger reports whether the text is a complete decimal integer that
// fits an int64.
func affinityInteger(s string) (int64, bool) {
	t := trimNumeric(s)
	if t == "" {
		return 0, false
	}
	i := 0
	if t[i] == '+' || t[i] == '-' {
		i++
	}
	if i == len(t) {
		return 0, false
	}
	for ; i < len(t); i++ {
		if t[i] < '0' || t[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// affinityReal reports whether the text is a complete decimal number.
func affinityReal(s string) (float64, bool) {
	t := trimNumeric(s)
	if t == "" {
		return 0, false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			continue
		}
		switch c {
		case '+', '-', '.', 'e', 'E':
			continue
		}
		return 0, false
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}
