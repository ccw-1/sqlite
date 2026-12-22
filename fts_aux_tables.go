package sqlite

import (
	"fmt"
	"sort"
	"strings"
)

// fts4aux and fts3tokenize, the two introspection modules that fts3 and fts4
// provide beside the full text tables themselves.

func fts4auxTargetName(args string) (string, error) {
	parts := splitTopLevel(args)
	if len(parts) != 1 {
		return "", fmt.Errorf("%w: fts4aux needs one table name", ErrSyntax)
	}
	name, _, err := scanName(strings.TrimSpace(parts[0]), 0)
	if err != nil || name == "" {
		return "", fmt.Errorf("%w: fts4aux table name", ErrSyntax)
	}
	return name, nil
}

func (db *DB) fts4auxRelation(tab *Table) ([]string, [][]Value, error) {
	name, err := fts4auxTargetName(tab.ModuleArgs)
	if err != nil {
		return nil, nil, err
	}
	target, err := db.tableLookup(name)
	if err != nil {
		return nil, nil, err
	}
	if !target.Virtual || (target.Module != "fts3" && target.Module != "fts4") {
		return nil, nil, fmt.Errorf("%w: fts4aux needs an fts3 or fts4 table", ErrNoTable)
	}
	names, rows, err := db.ftsRelation(target, nil)
	if err != nil {
		return nil, nil, err
	}
	tk := ftsTokenizerFor(target)
	type auxKey struct {
		term string
		col  int
	}
	docs := map[auxKey]map[int64]bool{}
	occ := map[auxKey]int{}
	note := func(k auxKey, doc int64) {
		set := docs[k]
		if set == nil {
			set = map[int64]bool{}
			docs[k] = set
		}
		set[doc] = true
		occ[k]++
	}
	for _, row := range rows {
		if len(row) < len(names)+1 {
			continue
		}
		doc := row[len(names)].Int
		for c := 0; c < len(names); c++ {
			for _, t := range tk.spans(funcBytesText(row[c])) {
				note(auxKey{term: t.word, col: c}, doc)
				note(auxKey{term: t.word, col: -1}, doc)
			}
		}
	}
	keys := make([]auxKey, 0, len(docs))
	for k := range docs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].term != keys[j].term {
			return keys[i].term < keys[j].term
		}
		if keys[i].col != keys[j].col {
			// The all-columns row comes first within a term.
			if keys[i].col < 0 {
				return true
			}
			if keys[j].col < 0 {
				return false
			}
			return keys[i].col < keys[j].col
		}
		return false
	})
	out := make([][]Value, 0, len(keys))
	for i, k := range keys {
		col := Value{}
		if k.col < 0 {
			col = Text("*")
		} else {
			col = Int(int64(k.col))
		}
		out = append(out, []Value{Text(k.term), col, Int(int64(len(docs[k]))), Int(int64(occ[k])), Int(int64(i + 1))})
	}
	return []string{"term", "col", "documents", "occurrences"}, out, nil
}

// tokenizerFromSpec builds a tokenizer from an fts3tokenize name and options.
func tokenizerFromSpec(spec string) (*ftsTokenizer, error) {
	spec = strings.TrimSpace(spec)
	name, rest := spec, ""
	if i := strings.IndexAny(spec, " \t"); i >= 0 {
		name, rest = spec[:i], strings.TrimSpace(spec[i:])
	}
	switch strings.ToLower(name) {
	case "simple":
		if rest != "" {
			return nil, fmt.Errorf("%w: simple tokenizer arguments", ErrSyntax)
		}
		return &ftsTokenizer{mode: ftsModeUnicode}, nil
	case "porter":
		if rest != "" {
			return nil, fmt.Errorf("%w: porter tokenizer arguments", ErrSyntax)
		}
		return &ftsTokenizer{mode: ftsModeUnicode, porter: true}, nil
	case "unicode61":
		if rest == "" {
			return ftsParseTokenizerSpec("unicode61")
		}
		return ftsParseTokenizerSpec("unicode61 " + rest)
	case "ascii":
		if rest == "" {
			return ftsParseTokenizerSpec("ascii")
		}
		return ftsParseTokenizerSpec("ascii " + rest)
	case "icu":
		return nil, fmt.Errorf("%w: unknown tokenizer: icu", ErrUnsupported)
	}
	return nil, fmt.Errorf("%w: unknown tokenizer: %s", ErrUnsupported, name)
}

func fts3tokenizeSpec(args string) (string, error) {
	parts := splitTopLevel(args)
	if len(parts) == 0 {
		return "", fmt.Errorf("%w: fts3tokenize needs a tokenizer", ErrSyntax)
	}
	first := strings.TrimSpace(parts[0])
	if first == "" {
		return "", fmt.Errorf("%w: fts3tokenize needs a tokenizer", ErrSyntax)
	}
	if first[0] == '\'' || first[0] == '"' {
		q := first[0]
		if len(first) < 2 || first[len(first)-1] != q {
			return "", fmt.Errorf("%w: unterminated tokenizer name", ErrSyntax)
		}
		first = first[1 : len(first)-1]
	}
	spec := first
	for _, extra := range parts[1:] {
		extra = strings.TrimSpace(extra)
		if len(extra) >= 2 && (extra[0] == '\'' || extra[0] == '"') && extra[len(extra)-1] == extra[0] {
			extra = extra[1 : len(extra)-1]
		}
		if extra != "" {
			spec += " " + extra
		}
	}
	return spec, nil
}

// tokenizeInput finds the text of the input column in the query's WHERE
// clause, which is what fts3tokenize tokenizes.
func tokenizeInput(q *selectQuery, tab *Table) (string, bool) {
	if q == nil {
		return "", false
	}
	for _, term := range andTerms(q.where) {
		bin, ok := term.(*qbin)
		if !ok || (bin.op != "=" && bin.op != "==") {
			continue
		}
		col, val := bin.left, bin.right
		if !isInputColumnRef(col, tab) {
			if !isInputColumnRef(bin.right, tab) {
				continue
			}
			col, val = bin.right, bin.left
		}
		_ = col
		if v, ok := constantValue(val); ok && v.Kind != KindNull {
			return funcBytesText(v), true
		}
	}
	return "", false
}

func isInputColumnRef(e qexpr, tab *Table) bool {
	c, ok := e.(*qcol)
	if !ok || !strings.EqualFold(c.name, "input") {
		return false
	}
	if c.table == "" {
		return true
	}
	return strings.EqualFold(c.table, tab.Name)
}

func fts3tokenizeRelation(tab *Table, q *selectQuery) ([]string, [][]Value, error) {
	spec, err := fts3tokenizeSpec(tab.ModuleArgs)
	if err != nil {
		return nil, nil, err
	}
	tk, err := tokenizerFromSpec(spec)
	if err != nil {
		return nil, nil, err
	}
	names := []string{"input", "token", "start", "end", "position"}
	input, ok := tokenizeInput(q, tab)
	if !ok {
		return names, nil, nil
	}
	toks := tk.spans(input)
	rows := make([][]Value, 0, len(toks))
	for i, t := range toks {
		rows = append(rows, []Value{Text(input), Text(t.word), Int(int64(t.start)), Int(int64(t.end)), Int(int64(i)), Int(int64(i + 1))})
	}
	return names, rows, nil
}
