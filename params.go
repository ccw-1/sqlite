package sqlite

import (
	"fmt"
	"strings"
)

// Bound parameters. A statement is parsed once with qparam nodes and the
// argument values are attached to those nodes before it runs, instead of
// substituting SQL literals into the text and parsing it again.

// paramBindings holds the values of one execution.
type paramBindings struct {
	vals []Value
}

// qparam is a ? or ?NNN placeholder.
type qparam struct {
	idx  int
	text string
	b    *paramBindings
	// given records that the placeholder's number came from the statement (?5, :name)
	// rather than from its position, so renumbering keeps it and only advances the
	// counter past it.
	given bool
}

func (e *qparam) eval(int64, []Value) (Value, error) {
	if e.b == nil || e.idx < 1 || e.idx > len(e.b.vals) {
		return Value{}, fmt.Errorf("%w: parameter %d is not bound", ErrSyntax, e.idx)
	}
	return e.b.vals[e.idx-1], nil
}

// argValue converts one argument, copying a string into the transaction's
// argument buffer instead of a fresh slice. The value is only valid until the
// row ends, which is what the insert loop needs; anything that keeps it copies.
func (t *Tx) argValue(a any) (Value, error) {
	if s, ok := a.(string); ok {
		start := len(t.argText)
		t.argText = append(t.argText, s...)
		return Value{Kind: KindText, Bytes: t.argText[start:len(t.argText):len(t.argText)]}, nil
	}
	return argValue(a)
}

// argValue converts a Go argument to a SQL value.
func argValue(a any) (Value, error) {
	switch x := a.(type) {
	case nil:
		return Null(), nil
	case bool:
		if x {
			return Int(1), nil
		}
		return Int(0), nil
	case int:
		return Int(int64(x)), nil
	case int8:
		return Int(int64(x)), nil
	case int16:
		return Int(int64(x)), nil
	case int32:
		return Int(int64(x)), nil
	case int64:
		return Int(x), nil
	case uint:
		return Int(int64(x)), nil
	case uint64:
		return Int(int64(x)), nil
	case float32:
		return Float(float64(x)), nil
	case float64:
		return Float(x), nil
	case string:
		return Text(x), nil
	case []byte:
		return Blob(append([]byte(nil), x...)), nil
	case Value:
		return x, nil
	}
	return Value{}, fmt.Errorf("sqlite: unsupported argument type %T", a)
}

// bindParams attaches the arguments to every placeholder in the statement and
// checks the count.
func bindParams(e qexpr, b *paramBindings) (int, error) {
	max := 0
	var walkErr error
	walkExpr(e, func(n qexpr) {
		p, ok := n.(*qparam)
		if !ok {
			return
		}
		p.b = b
		if p.idx > max {
			max = p.idx
		}
	})
	return max, walkErr
}

// numberParams renumbers the placeholders in e in the order they appear, so
// statements that are parsed in pieces share one numbering.
func numberParams(e qexpr, next *int) {
	walkExpr(e, func(n qexpr) {
		if p, ok := n.(*qparam); ok {
			if p.given {
				// An explicit number or a name keeps its index; a bare ? after it takes
				// the next number greater than the largest used so far, as in SQLite.
				if p.idx > *next {
					*next = p.idx
				}
				return
			}
			*next++
			p.idx = *next
		}
	})
}

// hasExplicitParamNumbers reports a ?NNN placeholder, whose number the piecewise
// parser and the text scanner would disagree about.
func hasExplicitParamNumbers(sql string) bool {
	for _, r := range scanParamRefs(sql) {
		if !r.named && r.end-r.start > 1 {
			return true
		}
	}
	return false
}

// renumberSelect gives the placeholders of a SELECT one statement wide
// numbering, because its clauses are parsed from separate text pieces.
func renumberSelect(q *selectQuery) {
	next := 0
	for i := range q.items {
		numberParams(q.items[i].expr, &next)
	}
	for i := range q.from {
		f := &q.from[i]
		for _, a := range f.funcArgs {
			numberParams(a, &next)
		}
		numberParams(f.on, &next)
	}
	numberParams(q.where, &next)
	for _, e := range q.group {
		numberParams(e, &next)
	}
	numberParams(q.having, &next)
	for i := range q.order {
		numberParams(q.order[i].expr, &next)
	}
}

// bindSelect binds arguments for a parsed SELECT and returns an error when the
// count does not match.
func bindSelect(q *selectQuery, args []any) error {
	b := &paramBindings{vals: make([]Value, len(args))}
	for i, a := range args {
		v, err := argValue(a)
		if err != nil {
			return err
		}
		b.vals[i] = v
	}
	max := 0
	want := func(e qexpr) error {
		m, err := bindParams(e, b)
		if err != nil {
			return err
		}
		if m > max {
			max = m
		}
		return nil
	}
	for i := range q.items {
		if err := want(q.items[i].expr); err != nil {
			return err
		}
	}
	if err := want(q.where); err != nil {
		return err
	}
	for _, e := range q.group {
		if err := want(e); err != nil {
			return err
		}
	}
	if err := want(q.having); err != nil {
		return err
	}
	for i := range q.order {
		if err := want(q.order[i].expr); err != nil {
			return err
		}
	}
	for i := range q.from {
		if err := want(q.from[i].on); err != nil {
			return err
		}
	}
	if max == 0 {
		return nil
	}
	if max > len(args) {
		return fmt.Errorf("sqlite: %d arguments for %d placeholders", len(args), max)
	}
	if len(args) > max {
		return fmt.Errorf("sqlite: %d arguments for %d placeholders", len(args), max)
	}
	return nil
}

// Statement classification cache. Every Exec used to scan the SQL text for
// placeholders, subqueries and RETURNING; the answer only depends on the text,
// so it is cached per statement.
const (
	kindParamInsert uint8 = 1 << iota
	kindParamDML
	// kindNamedParam records that the statement uses :name, @name or $name
	// placeholders, which the insert plan cache does not run.
	kindNamedParam
)

func (db *DB) stmtParamKind(sql string) uint8 {
	db.kindMu.Lock()
	k, ok := db.stmtKinds[sql]
	db.kindMu.Unlock()
	if ok {
		return k
	}
	var kk uint8
	if len(sql) > 0 {
		if !sqlHasSubquery(sql) {
			if _, _, ret := splitReturning(sql); !ret {
				if has, _ := sqlParams(sql); has {
					i := skipSpace(sql, 0)
					switch {
					case hasWordAt(sql, i, "INSERT"):
						kk = kindParamInsert
					case hasWordAt(sql, i, "UPDATE"), hasWordAt(sql, i, "DELETE"):
						kk = kindParamDML
					}
					if kk != 0 && hasNamedParams(sql) {
						kk |= kindNamedParam
					}
				}
			}
		}
	}
	db.kindMu.Lock()
	if db.stmtKinds == nil || len(db.stmtKinds) >= 512 {
		db.stmtKinds = make(map[string]uint8)
	}
	db.stmtKinds[sql] = kk
	db.kindMu.Unlock()
	return kk
}

// sqlParams counts the placeholders in a statement and reports the highest
// index used.
func sqlParams(sql string) (bool, int) {
	max := 0
	found := false
	for _, r := range scanParamRefs(sql) {
		found = true
		if r.idx > max {
			max = r.idx
		}
	}
	return found, max
}

// sqlHasSubquery reports whether a statement contains a parenthesised SELECT or
// WITH, which takes the text binding path because subqueries are expanded
// before parsing.
func sqlHasSubquery(sql string) bool {
	lower := strings.ToLower(sql)
	for i := 0; i < len(lower); i++ {
		if lower[i] != '(' {
			continue
		}
		j := i + 1
		for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t' || lower[j] == '\n' || lower[j] == '\r') {
			j++
		}
		if strings.HasPrefix(lower[j:], "select") || strings.HasPrefix(lower[j:], "with") {
			return true
		}
	}
	return false
}

// paramRef is one placeholder occurrence found by scanParamRefs.
type paramRef struct {
	start, end int
	idx        int
	name       string
	named      bool
}

// isParamNameByte reports whether c can continue a named parameter.
func isParamNameByte(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// scanParamRefs finds every placeholder in a statement and assigns it the same
// index the lexer will use: ? and ?NNN count upwards, and a named parameter
// takes the next index on its first appearance and keeps it afterwards.
func scanParamRefs(sql string) []paramRef {
	var refs []paramRef
	next := 0
	names := map[string]int{}
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '\'', '"', '`':
			q := sql[i]
			i++
			for i < len(sql) {
				if sql[i] == q {
					if i+1 < len(sql) && sql[i+1] == q {
						i++
						continue
					}
					break
				}
				i++
			}
		case '[':
			for i < len(sql) && sql[i] != ']' {
				i++
			}
		case '-':
			if i+1 < len(sql) && sql[i+1] == '-' {
				for i < len(sql) && sql[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				i += 2
				for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
					i++
				}
				i++
			}
		case '?':
			j := i + 1
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			n := 0
			if j > i+1 {
				for k := i + 1; k < j; k++ {
					n = n*10 + int(sql[k]-'0')
				}
				next = n
			} else {
				next++
				n = next
			}
			refs = append(refs, paramRef{start: i, end: j, idx: n})
			i = j - 1
		case ':', '@', '$':
			j := i + 1
			for j < len(sql) && isParamNameByte(sql[j]) {
				j++
			}
			if j == i+1 {
				continue
			}
			name := sql[i+1 : j]
			idx, ok := names[name]
			if !ok {
				next++
				idx = next
				names[name] = idx
			}
			refs = append(refs, paramRef{start: i, end: j, idx: idx, name: name, named: true})
			i = j - 1
		}
	}
	return refs
}

// hasNamedParams reports whether a statement uses :name, @name or $name.
func hasNamedParams(sql string) bool {
	for _, r := range scanParamRefs(sql) {
		if r.named {
			return true
		}
	}
	return false
}

// paramNameIndex maps a named parameter to its index.
func paramNameIndex(sql string) map[string]int {
	out := map[string]int{}
	for _, r := range scanParamRefs(sql) {
		if r.named {
			out[r.name] = r.idx
		}
	}
	return out
}
