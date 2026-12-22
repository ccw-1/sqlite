package sqlite

import "strings"

// qcollate attaches a collation name to an expression. It evaluates to the
// value of its operand; comparisons and ordering read the collation from it.
type qcollate struct {
	e    qexpr
	coll string
}

func (e *qcollate) eval(rowid int64, vals []Value) (Value, error) {
	return e.e.eval(rowid, vals)
}

func exprCollation(e qexpr) string {
	switch x := e.(type) {
	case *qcollate:
		return strings.ToUpper(x.coll)
	case *qcol:
		return strings.ToUpper(x.coll)
	case *qcast:
		return exprCollation(x.e)
	}
	return ""
}

func compareCollated(a, b Value, coll string) int {
	if coll == "" || coll == "BINARY" {
		return compareValues(a, b)
	}
	return compareIndexValue(a, b, coll)
}

func foldForKey(v Value, coll string) Value {
	if v.Kind != KindText {
		return v
	}
	switch strings.ToUpper(coll) {
	case "NOCASE":
		return Text(asciiFold(string(v.Bytes)))
	case "RTRIM":
		return Text(strings.TrimRight(string(v.Bytes), " "))
	case "DECIMAL":
		return Text(decimalCanonical(string(v.Bytes)))
	case "UINT":
		return Text(uintCanonical(string(v.Bytes)))
	}
	return Text(userCollationCanonical(coll, string(v.Bytes)))
}

func normalizedKey(vals []Value, colls []string) []Value {
	need := false
	for _, c := range colls {
		if c != "" && !strings.EqualFold(c, "BINARY") {
			need = true
			break
		}
	}
	if !need {
		return vals
	}
	out := make([]Value, len(vals))
	for i, v := range vals {
		c := ""
		if i < len(colls) {
			c = colls[i]
		}
		out[i] = foldForKey(v, c)
	}
	return out
}

func dedupeKey(vals []Value, colls []string) string {
	return groupKey(normalizedKey(vals, colls))
}

func selectCollations(items []selectItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = exprCollation(it.expr)
	}
	return out
}

func groupCollations(exprs []qexpr) []string {
	out := make([]string, len(exprs))
	for i, e := range exprs {
		out[i] = exprCollation(e)
	}
	return out
}
