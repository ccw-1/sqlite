package sqlite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

func jsonDecode(s string) (interface{}, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing JSON data")
	}
	return v, nil
}

func jsonPath(v interface{}, path string) (interface{}, bool) {
	if path == "" || path == "$" {
		return v, true
	}
	if !strings.HasPrefix(path, "$") {
		return nil, false
	}
	i := 1
	for i < len(path) {
		switch path[i] {
		case '.':
			i++
			key := ""
			if i < len(path) && path[i] == '"' {
				var ok bool
				key, i, ok = parseQuotedJSONPathKey(path, i)
				if !ok {
					return nil, false
				}
			} else {
				start := i
				for i < len(path) && path[i] != '.' && path[i] != '[' {
					i++
				}
				if start == i {
					return nil, false
				}
				key = path[start:i]
			}
			obj, ok := v.(map[string]interface{})
			if !ok {
				return nil, false
			}
			v, ok = obj[key]
			if !ok {
				return nil, false
			}
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil, false
			}
			idxText := strings.TrimSpace(path[i+1 : i+end])
			i += end + 1
			arr, ok := v.([]interface{})
			if !ok {
				return nil, false
			}
			n := 0
			if strings.HasPrefix(idxText, "#-") {
				rel, err := strconv.Atoi(idxText[2:])
				if err != nil || rel <= 0 {
					return nil, false
				}
				n = len(arr) - rel
			} else {
				var err error
				n, err = strconv.Atoi(idxText)
				if err != nil {
					return nil, false
				}
			}
			if n < 0 || n >= len(arr) {
				return nil, false
			}
			v = arr[n]
		default:
			return nil, false
		}
	}
	return v, true
}

func jsonText(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func jsonSQL(v interface{}) Value {
	switch x := v.(type) {
	case nil:
		return Null()
	case bool:
		if x {
			return Int(1)
		}
		return Int(0)
	case string:
		return Text(x)
	case json.Number:
		s := string(x)
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return Null()
			}
			return Float(f)
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			f, _ := strconv.ParseFloat(s, 64)
			return Float(f)
		}
		return Int(n)
	case float64:
		return Float(x)
	case []interface{}, map[string]interface{}:
		return Text(jsonText(x))
	}
	return Null()
}

func jsonValueArg(v Value) interface{} {
	switch v.Kind {
	case KindNull:
		return nil
	case KindInt:
		return v.Int
	case KindFloat:
		return v.Float
	case KindText, KindBlob:
		return v.Text(EncUTF8)
	}
	return nil
}

func jsonValidValue(v Value) bool {
	if v.Kind == KindBlob {
		_, err := decodeJSONB(v.Bytes)
		return err == nil
	}
	if v.Kind != KindText {
		return false
	}
	_, err := jsonDecode(v.Text(EncUTF8))
	return err == nil
}

func jsonTypeName(v interface{}) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "true"
	case json.Number:
		return "integer"
	case float64:
		return "real"
	case string:
		return "text"
	case []interface{}:
		return "array"
	case map[string]interface{}:
		return "object"
	}
	return ""
}

func jsonTypeArg(v interface{}) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return "real"
		}
		return "integer"
	}
	return jsonTypeName(v)
}

func jsonFunction(name string, args []Value) (Value, error) {
	switch name {
	case "json_valid":
		if len(args) < 1 || len(args) > 2 {
			return Value{}, fmt.Errorf("%w: json_valid arity", ErrSyntax)
		}
		if len(args) == 2 {
			if args[1].Kind == KindNull {
				return Value{}, fmt.Errorf("%w: FLAGS to json_valid is NULL", ErrConstraint)
			}
			return jsonValidFlags(args[0], int64(valueFloatOrZero(args[1])))
		}
		if args[0].Kind == KindNull {
			return Int(0), nil
		}
		if jsonValidValue(args[0]) {
			return Int(1), nil
		}
		return Int(0), nil
	case "json", "jsonb":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		if name == "jsonb" && args[0].Kind == KindBlob {
			if _, err := decodeJSONB(args[0].Bytes); err == nil {
				return Blob(append([]byte(nil), args[0].Bytes...)), nil
			}
		}
		if name == "jsonb" && args[0].Kind == KindText {
			text := args[0].Text(EncUTF8)
			if b, err := jsonbFromTextRaw(text); err == nil {
				return Blob(b), nil
			}
			if b, err := jsonbFromJSON5Raw(text); err == nil {
				return Blob(b), nil
			}
		}
		v, err := jsonDecodeValue(args[0])
		if err != nil {
			return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
		}
		if name == "jsonb" {
			return Blob(encodeJSONB(v)), nil
		}
		return Text(jsonText(v)), nil
	case "json_quote":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: json_quote arity", ErrSyntax)
		}
		return Text(jsonText(jsonValueArg(args[0]))), nil
	case "json_type":
		if len(args) < 1 || len(args) > 2 {
			return Value{}, fmt.Errorf("%w: json_type arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		v, err := jsonDecodeValue(args[0])
		if err != nil {
			return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
		}
		if len(args) == 2 {
			var ok bool
			v, ok = jsonPath(v, args[1].Text(EncUTF8))
			if !ok {
				return Null(), nil
			}
		}
		return Text(jsonTypeArg(v)), nil
	case "json_array":
		arr := make([]interface{}, len(args))
		for i, a := range args {
			arr[i] = jsonValueArg(a)
		}
		return Text(jsonText(arr)), nil
	case "json_object":
		if len(args)%2 != 0 {
			return Value{}, fmt.Errorf("%w: json_object needs pairs", ErrConstraint)
		}
		obj := make(map[string]interface{}, len(args)/2)
		for i := 0; i < len(args); i += 2 {
			if args[i].Kind == KindNull {
				return Value{}, fmt.Errorf("%w: JSON object key is NULL", ErrConstraint)
			}
			obj[args[i].Text(EncUTF8)] = jsonValueArg(args[i+1])
		}
		return Text(jsonText(obj)), nil
	case "json_extract":
		if len(args) < 2 {
			return Value{}, fmt.Errorf("%w: json_extract arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		v, err := jsonDecodeValue(args[0])
		if err != nil {
			return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
		}
		cur, ok := jsonPath(v, args[1].Text(EncUTF8))
		if !ok {
			return Null(), nil
		}
		return jsonSQL(cur), nil
	}
	return Value{}, fmt.Errorf("%w: function %s", ErrUnsupported, name)
}

var _ = bytes.MinRead

func jsonArrowFunction(name string, args []Value) (Value, error) {
	if name == "json_array_length" {
		if len(args) < 1 || len(args) > 2 {
			return Value{}, fmt.Errorf("%w: json_array_length arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		v, err := jsonDecodeValue(args[0])
		if err != nil {
			return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
		}
		if len(args) == 2 {
			if args[1].Kind == KindNull {
				return Null(), nil
			}
			var ok bool
			v, ok = jsonPath(v, args[1].Text(EncUTF8))
			if !ok {
				return Null(), nil
			}
		}
		arr, ok := v.([]interface{})
		if !ok {
			return Int(0), nil
		}
		return Int(int64(len(arr))), nil
	}
	if len(args) != 2 {
		return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull {
		return Null(), nil
	}
	v, err := jsonDecodeValue(args[0])
	if err != nil {
		return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	path := ""
	switch args[1].Kind {
	case KindInt:
		if args[1].Int < 0 {
			path = fmt.Sprintf("$[#%d]", args[1].Int)
		} else {
			path = fmt.Sprintf("$[%d]", args[1].Int)
		}
	case KindText, KindBlob:
		path = args[1].Text(EncUTF8)
		if path == "" {
			path = "$"
		} else if path[0] != '$' {
			if strings.HasPrefix(path, "[") {
				path = "$" + path
			} else {
				path = "$." + path
			}
		}
	default:
		return Null(), nil
	}
	val, ok := jsonPath(v, path)
	if !ok {
		return Null(), nil
	}
	if name == "__json_arrow_text" {
		return jsonSQL(val), nil
	}
	return Text(jsonText(val)), nil
}

func parseQuotedJSONPathKey(s string, i int) (string, int, bool) {
	start := i
	i++
	for i < len(s) {
		if s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == '"' {
			v, err := strconv.Unquote(s[start : i+1])
			if err != nil {
				return "", i, false
			}
			return v, i + 1, true
		}
		i++
	}
	return "", i, false
}
