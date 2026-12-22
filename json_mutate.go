package sqlite

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type jsonStep struct {
	key     string
	index   int
	isIndex bool
	append  bool
}

func jsonParsePath(path string) ([]jsonStep, bool) {
	if path == "" || path == "$" {
		return nil, true
	}
	if !strings.HasPrefix(path, "$") {
		return nil, false
	}
	var out []jsonStep
	i := 1
	for i < len(path) {
		switch path[i] {
		case '.':
			i++
			if i < len(path) && path[i] == '"' {
				key, next, ok := parseQuotedJSONPathKey(path, i)
				if !ok {
					return nil, false
				}
				out = append(out, jsonStep{key: key})
				i = next
				continue
			}
			start := i
			for i < len(path) && path[i] != '.' && path[i] != '[' {
				i++
			}
			if start == i {
				return nil, false
			}
			out = append(out, jsonStep{key: path[start:i]})
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil, false
			}
			txt := strings.TrimSpace(path[i+1 : i+end])
			i += end + 1
			if txt == "#" {
				out = append(out, jsonStep{isIndex: true, append: true})
				break
			}
			n := 0
			if strings.HasPrefix(txt, "#-") {
				rel, err := strconv.Atoi(txt[2:])
				if err != nil || rel <= 0 {
					return nil, false
				}
				n = -rel
			} else {
				var err error
				n, err = strconv.Atoi(txt)
				if err != nil {
					return nil, false
				}
			}
			out = append(out, jsonStep{index: n, isIndex: true})
		default:
			return nil, false
		}
	}
	return out, true
}

func jsonSetNode(node interface{}, steps []jsonStep, val interface{}, mode int) (interface{}, bool) {
	if len(steps) == 0 {
		if mode == 2 {
			return node, false
		}
		return val, true
	}
	st := steps[0]
	if st.isIndex {
		arr, ok := node.([]interface{})
		if !ok {
			return node, false
		}
		if st.append {
			if mode == 2 {
				return node, false
			}
			child, changed := jsonSetNode(nil, steps[1:], val, mode)
			if !changed {
				return node, false
			}
			return append(arr, child), true
		}
		idx := st.index
		if idx < 0 {
			idx = len(arr) + idx
		}
		if idx < 0 || idx > len(arr) {
			return node, false
		}
		if idx == len(arr) {
			if mode == 2 {
				return node, false
			}
			child, changed := jsonSetNode(nil, steps[1:], val, mode)
			if !changed {
				return node, false
			}
			return append(arr, child), true
		}
		if len(steps) == 1 {
			// The element exists: only insert leaves it alone.
			if mode == 1 {
				return node, false
			}
			out := append([]interface{}(nil), arr...)
			out[idx] = val
			return out, true
		}
		child, changed := jsonSetNode(arr[idx], steps[1:], val, mode)
		if !changed {
			return node, false
		}
		arr = append([]interface{}(nil), arr...)
		arr[idx] = child
		return arr, true
	}
	obj, ok := node.(map[string]interface{})
	if !ok {
		return node, false
	}
	child, exists := obj[st.key]
	if len(steps) == 1 {
		if exists && mode == 1 {
			return node, false
		}
		if !exists && mode == 2 {
			return node, false
		}
		out := make(map[string]interface{}, len(obj)+1)
		for k, v := range obj {
			out[k] = v
		}
		out[st.key] = val
		return out, true
	}
	if !exists {
		if mode == 2 {
			return node, false
		}
		child = nil
	}
	next, changed := jsonSetNode(child, steps[1:], val, mode)
	if !changed {
		return node, false
	}
	out := make(map[string]interface{}, len(obj)+1)
	for k, v := range obj {
		out[k] = v
	}
	out[st.key] = next
	return out, true
}

func jsonRemoveNode(node interface{}, steps []jsonStep) interface{} {
	if len(steps) == 0 {
		return nil
	}
	st := steps[0]
	if st.isIndex {
		arr, ok := node.([]interface{})
		if !ok {
			return node
		}
		idx := st.index
		if idx < 0 {
			idx = len(arr) + idx
		}
		if idx < 0 || idx >= len(arr) {
			return node
		}
		if len(steps) == 1 {
			out := append([]interface{}(nil), arr[:idx]...)
			return append(out, arr[idx+1:]...)
		}
		out := append([]interface{}(nil), arr...)
		out[idx] = jsonRemoveNode(out[idx], steps[1:])
		return out
	}
	obj, ok := node.(map[string]interface{})
	if !ok {
		return node
	}
	if len(steps) == 1 {
		out := make(map[string]interface{}, len(obj))
		for k, v := range obj {
			if k != st.key {
				out[k] = v
			}
		}
		return out
	}
	child, exists := obj[st.key]
	if !exists {
		return node
	}
	out := make(map[string]interface{}, len(obj))
	for k, v := range obj {
		out[k] = v
	}
	out[st.key] = jsonRemoveNode(child, steps[1:])
	return out
}

func jsonPatchNode(target, patch interface{}) interface{} {
	pobj, ok := patch.(map[string]interface{})
	if !ok {
		return patch
	}
	tobj, ok := target.(map[string]interface{})
	if !ok {
		tobj = make(map[string]interface{})
	}
	out := make(map[string]interface{}, len(tobj)+len(pobj))
	for k, v := range tobj {
		out[k] = v
	}
	for k, v := range pobj {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = jsonPatchNode(out[k], v)
	}
	return out
}

func jsonMutation(name string, args []Value) (Value, error) {
	if len(args) < 1 || args[0].Kind == KindNull {
		return Null(), nil
	}
	root, err := jsonDecodeValue(args[0])
	if err != nil {
		return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	switch name {
	case "json_array_insert":
		if len(args) < 2 || (len(args)-1)%2 != 0 {
			return Value{}, fmt.Errorf("%w: json_array_insert needs path/value pairs", ErrSyntax)
		}
		for i := 1; i < len(args); i += 2 {
			steps, ok := jsonParsePath(args[i].Text(EncUTF8))
			if !ok {
				return Value{}, fmt.Errorf("%w: bad JSON path", ErrSyntax)
			}
			changed, err := jsonArrayInsert(&root, steps, jsonValueArg(args[i+1]), args[i].Text(EncUTF8))
			if err != nil {
				return Value{}, err
			}
			_ = changed
		}
		return Text(jsonText(root)), nil
	case "json_remove":
		if len(args) < 2 {
			return Value{}, fmt.Errorf("%w: json_remove arity", ErrSyntax)
		}
		for _, p := range args[1:] {
			steps, ok := jsonParsePath(p.Text(EncUTF8))
			if !ok {
				return Value{}, fmt.Errorf("%w: bad JSON path", ErrSyntax)
			}
			root = jsonRemoveNode(root, steps)
		}
		return Text(jsonText(root)), nil
	case "json_patch":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: json_patch arity", ErrSyntax)
		}
		patch, err := jsonDecode(args[1].Text(EncUTF8))
		if err != nil {
			return Value{}, fmt.Errorf("%w: malformed JSON patch", ErrConstraint)
		}
		return Text(jsonText(jsonPatchNode(root, patch))), nil
	}
	mode := 0
	switch name {
	case "json_insert":
		mode = 1
	case "json_replace":
		mode = 2
	}
	if (len(args)-1)%2 != 0 {
		return Value{}, fmt.Errorf("%w: %s needs path/value pairs", ErrSyntax, name)
	}
	for i := 1; i < len(args); i += 2 {
		steps, ok := jsonParsePath(args[i].Text(EncUTF8))
		if !ok {
			return Value{}, fmt.Errorf("%w: bad JSON path", ErrSyntax)
		}
		root, _ = jsonSetNode(root, steps, jsonValueArg(args[i+1]), mode)
	}
	return Text(jsonText(root)), nil
}

// jsonArrayInsert inserts val at the array position named by the last path step,
// shifting the elements after it. The path must end at an array element, missing
// containers along the way are created, and an index past the end leaves the
// document unchanged, as the C library's json_array_insert does.
func jsonArrayInsert(root *interface{}, steps []jsonStep, val interface{}, pathText string) (bool, error) {
	if len(steps) == 0 {
		return false, nil
	}
	last := steps[len(steps)-1]
	if !last.isIndex {
		return false, fmt.Errorf("%w: not an array element: '%s'", ErrConstraint, pathText)
	}
	// Create any missing containers along the way, as json_insert does.
	created := *root
	if len(steps) > 1 {
		created, _ = jsonSetNode(*root, steps[:len(steps)-1], []interface{}{}, 1)
	}
	parent := created
	for _, st := range steps[:len(steps)-1] {
		if st.isIndex {
			arr, ok := parent.([]interface{})
			if !ok {
				return false, nil
			}
			idx := st.index
			if st.append {
				idx = len(arr) - 1
			}
			if idx < 0 {
				idx = len(arr) + idx
			}
			if idx < 0 || idx >= len(arr) {
				return false, nil
			}
			parent = arr[idx]
			continue
		}
		obj, ok := parent.(map[string]interface{})
		if !ok {
			return false, nil
		}
		parent = obj[st.key]
	}
	arr, ok := parent.([]interface{})
	if !ok {
		return false, nil
	}
	idx := last.index
	if last.append {
		idx = len(arr)
	} else if idx < 0 {
		idx = len(arr) + idx
	}
	if idx < 0 || idx > len(arr) {
		return false, nil
	}
	out := make([]interface{}, 0, len(arr)+1)
	out = append(out, arr[:idx]...)
	out = append(out, val)
	out = append(out, arr[idx:]...)
	if len(steps) == 1 {
		*root = out
		return true, nil
	}
	// Put the rebuilt array back at its path.
	*root, _ = jsonSetNode(*root, steps[:len(steps)-1], out, 0)
	return true, nil
}

func jsonGroupArray(vals []Value) string {
	arr := make([]interface{}, len(vals))
	for i, v := range vals {
		arr[i] = jsonValueArg(v)
	}
	return jsonText(arr)
}

func jsonGroupObject(keys, vals []Value) string {
	var b strings.Builder
	b.WriteByte('{')
	n := 0
	for i := range keys {
		if keys[i].Kind == KindNull {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		kb, _ := json.Marshal(funcBytesText(keys[i]))
		b.Write(kb)
		b.WriteByte(':')
		b.WriteString(jsonText(jsonValueArg(vals[i])))
	}
	b.WriteByte('}')
	return b.String()
}

var _ = json.Number("")
