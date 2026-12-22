package sqlite

import (
	"fmt"
	"strconv"
)

var jsonEachColumns = []string{"key", "value", "type", "atom", "id", "parent", "fullkey", "path"}

type jsonbChild struct {
	key   string
	value *jsonbNode
	rowID int64
}

type jsonbNode struct {
	typ      byte
	off      int
	total    int
	payload  []byte
	children []jsonbChild
}

func jsonbBytesForEach(v Value) ([]byte, error) {
	switch v.Kind {
	case KindText:
		if b, err := jsonbFromTextRaw(v.Text(EncUTF8)); err == nil {
			return b, nil
		}
		return jsonbFromJSON5Raw(v.Text(EncUTF8))
	case KindBlob:
		if _, err := decodeJSONB(v.Bytes); err == nil {
			return append([]byte(nil), v.Bytes...), nil
		}
		text := string(v.Bytes)
		if b, err := jsonbFromTextRaw(text); err == nil {
			return b, nil
		}
		return jsonbFromJSON5Raw(text)
	case KindInt:
		txt := strconv.FormatInt(v.Int, 10)
		return append(jsonbHeader(3, len(txt)), txt...), nil
	case KindFloat:
		txt := formatRealText(v.Float)
		return append(jsonbHeader(5, len(txt)), txt...), nil
	}
	return nil, fmt.Errorf("not JSON")
}

func parseJSONBNode(b []byte, off int) (*jsonbNode, error) {
	if off < 0 || off >= len(b) {
		return nil, fmt.Errorf("JSONB offset out of range")
	}
	po, pl, total, typ, err := jsonbElement(b[off:])
	if err != nil {
		return nil, err
	}
	n := &jsonbNode{typ: typ, off: off, total: total, payload: b[off+po : off+po+pl]}
	if typ != 11 && typ != 12 {
		return n, nil
	}
	cursor := off + po
	end := cursor + pl
	for cursor < end {
		if typ == 11 {
			child, err := parseJSONBNode(b, cursor)
			if err != nil {
				return nil, err
			}
			n.children = append(n.children, jsonbChild{value: child, rowID: int64(child.off)})
			cursor += child.total
			continue
		}
		key, err := parseJSONBNode(b, cursor)
		if err != nil {
			return nil, err
		}
		keyText := ""
		if kv, err := decodeJSONB(b[key.off : key.off+key.total]); err == nil {
			if s, ok := kv.(string); ok {
				keyText = s
			}
		}
		if keyText == "" {
			keyText = string(key.payload)
		}
		cursor += key.total
		val, err := parseJSONBNode(b, cursor)
		if err != nil {
			return nil, err
		}
		n.children = append(n.children, jsonbChild{key: keyText, value: val, rowID: int64(key.off)})
		cursor += val.total
	}
	return n, nil
}

func jsonbSelectPath(root *jsonbNode, steps []jsonStep) (*jsonbNode, int64, Value, string, string, bool) {
	node := root
	rowID := int64(root.off)
	key := Null()
	fullkey := "$"
	parentPath := "$"
	for _, st := range steps {
		if st.append {
			return nil, 0, Null(), "", "", false
		}
		if st.isIndex {
			idx := st.index
			if idx < 0 {
				idx = len(node.children) + idx
			}
			if node.typ != 11 || idx < 0 || idx >= len(node.children) {
				return nil, 0, Null(), "", "", false
			}
			ch := node.children[idx]
			node = ch.value
			rowID = ch.rowID
			parentPath = fullkey
			fullkey = fullkey + "[" + strconv.Itoa(idx) + "]"
			key = Int(int64(idx))
			continue
		}
		if node.typ != 12 {
			return nil, 0, Null(), "", "", false
		}
		found := false
		for _, ch := range node.children {
			if ch.key == st.key {
				node = ch.value
				rowID = ch.rowID
				parentPath = fullkey
				fullkey = fullkey + "." + st.key
				key = Text(st.key)
				found = true
				break
			}
		}
		if !found {
			return nil, 0, Null(), "", "", false
		}
	}
	return node, rowID, key, fullkey, parentPath, true
}

func jsonbNodeValue(b []byte, n *jsonbNode) interface{} {
	v, err := decodeJSONB(b[n.off : n.off+n.total])
	if err != nil {
		return nil
	}
	return v
}

func jsonEachRelation(name string, args []qexpr) ([]string, [][]Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return nil, nil, fmt.Errorf("%w: %s arity", ErrSyntax, name)
	}
	vals := make([]Value, len(args))
	for i, a := range args {
		v, err := a.eval(0, nil)
		if err != nil {
			return nil, nil, err
		}
		vals[i] = v
	}
	if vals[0].Kind == KindNull {
		return append([]string(nil), jsonEachColumns...), nil, nil
	}
	b, err := jsonbBytesForEach(vals[0])
	if err != nil {
		return nil, nil, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	root, err := parseJSONBNode(b, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	path := "$"
	if len(vals) == 2 {
		if vals[1].Kind == KindNull {
			return nil, nil, fmt.Errorf("%w: JSON path is NULL", ErrConstraint)
		}
		path = vals[1].Text(EncUTF8)
	}
	steps, ok := jsonParsePath(path)
	if !ok {
		return append([]string(nil), jsonEachColumns...), nil, nil
	}
	node, rowID, selKey, selFullkey, selParentPath, ok := jsonbSelectPath(root, steps)
	if !ok {
		return append([]string(nil), jsonEachColumns...), nil, nil
	}
	var rows [][]Value
	emit := func(n *jsonbNode, key Value, fullkey, parentPath string, rowID, parent int64) {
		v := jsonbNodeValue(b, n)
		typ := jsonTypeArg(v)
		atom := jsonSQL(v)
		val := atom
		if n.typ == 11 || n.typ == 12 {
			val = Text(jsonText(v))
			atom = Null()
		}
		pv := Null()
		if parent >= 0 {
			pv = Int(parent)
		}
		rows = append(rows, []Value{key, val, Text(typ), atom, Int(rowID), pv, Text(fullkey), Text(parentPath)})
	}
	var walk func(n *jsonbNode, key Value, fullkey, parentPath string, rowID, parent int64, recurse bool)
	walk = func(n *jsonbNode, key Value, fullkey, parentPath string, rowID, parent int64, recurse bool) {
		emit(n, key, fullkey, parentPath, rowID, parent)
		if !recurse || (n.typ != 11 && n.typ != 12) {
			return
		}
		for i, ch := range n.children {
			if n.typ == 12 {
				walk(ch.value, Text(ch.key), fullkey+"."+ch.key, fullkey, ch.rowID, rowID, true)
			} else {
				walk(ch.value, Int(int64(i)), fullkey+"["+strconv.Itoa(i)+"]", fullkey, ch.rowID, rowID, true)
			}
		}
	}
	if name == "json_tree" {
		walk(node, selKey, selFullkey, selParentPath, rowID, -1, true)
	} else if node.typ == 11 || node.typ == 12 {
		for i, ch := range node.children {
			if node.typ == 12 {
				walk(ch.value, Text(ch.key), selFullkey+"."+ch.key, selFullkey, ch.rowID, -1, false)
			} else {
				walk(ch.value, Int(int64(i)), selFullkey+"["+strconv.Itoa(i)+"]", selFullkey, ch.rowID, -1, false)
			}
		}
	} else {
		walk(node, Null(), selFullkey, selFullkey, rowID, -1, true)
	}
	for i := range rows {
		rows[i] = append(rows[i], Int(int64(i)))
	}
	return append([]string(nil), jsonEachColumns...), rows, nil
}
