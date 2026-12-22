package sqlite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

func jsonPrettyValue(v interface{}, indent string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

func jsonPrettyFunction(args []Value) (Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return Value{}, fmt.Errorf("%w: json_pretty arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	v, err := jsonDecodeValue(args[0])
	if err != nil {
		return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	indent := "    "
	if len(args) == 2 {
		if args[1].Kind == KindNull {
			return Null(), nil
		}
		indent = args[1].Text(EncUTF8)
	}
	return Text(jsonPrettyValue(v, indent)), nil
}

func jsonErrorPosition(s string) int {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		if se, ok := err.(*json.SyntaxError); ok && se.Offset > 0 {
			return int(se.Offset)
		}
		return 1
	}
	var extra interface{}
	err := dec.Decode(&extra)
	if err == nil {
		return 1
	}
	if err == io.EOF {
		return 0
	}
	if se, ok := err.(*json.SyntaxError); ok && se.Offset > 0 {
		return int(se.Offset)
	}
	return 1
}

func jsonErrorPositionFunction(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: json_error_position arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	return Int(int64(jsonErrorPosition(args[0].Text(EncUTF8)))), nil
}

func jsonValidFlags(v Value, flags int64) (Value, error) {
	if flags < 1 || flags > 15 {
		return Value{}, fmt.Errorf("%w: FLAGS to json_valid must be between 1 and 15", ErrConstraint)
	}
	if v.Kind == KindBlob && flags&(4|8) != 0 {
		if _, err := decodeJSONB(v.Bytes); err == nil {
			return Int(1), nil
		}
		return Int(0), nil
	}
	if (flags&1) == 0 && (flags&2) == 0 {
		return Int(0), nil
	}
	if v.Kind != KindText {
		return Int(0), nil
	}
	_, err := jsonDecode(v.Text(EncUTF8))
	if err == nil && flags&1 != 0 {
		return Int(1), nil
	}
	if flags&2 != 0 && json5Like(v.Text(EncUTF8)) {
		return Int(1), nil
	}
	return Int(0), nil
}

// json5Like accepts a small JSON5 subset: unquoted object keys, single quotes,
// and comments are outside this helper, so only the strict form is accepted.
func json5Like(s string) bool {
	_, err := json5ToJSON(s)
	return err == nil
}
