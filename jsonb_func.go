package sqlite

import (
	"fmt"
	"strings"
)

func jsonBFunction(name string, args []Value) (Value, error) {
	switch name {
	case "jsonb_array":
		arr := make([]interface{}, len(args))
		for i, a := range args {
			arr[i] = jsonValueArg(a)
		}
		return Blob(encodeJSONB(arr)), nil
	case "jsonb_object":
		if len(args)%2 != 0 {
			return Value{}, fmt.Errorf("%w: jsonb_object needs pairs", ErrConstraint)
		}
		obj := make(map[string]interface{}, len(args)/2)
		for i := 0; i < len(args); i += 2 {
			if args[i].Kind == KindNull {
				return Value{}, fmt.Errorf("%w: JSON object key is NULL", ErrConstraint)
			}
			obj[funcBytesText(args[i])] = jsonValueArg(args[i+1])
		}
		return Blob(encodeJSONB(obj)), nil
	case "jsonb_extract":
		if len(args) < 2 || args[0].Kind == KindNull {
			if len(args) < 2 {
				return Value{}, fmt.Errorf("%w: jsonb_extract arity", ErrSyntax)
			}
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
		switch cur.(type) {
		case map[string]interface{}, []interface{}:
			return Blob(encodeJSONB(cur)), nil
		default:
			return jsonSQL(cur), nil
		}
	}
	base := ""
	switch name {
	case "jsonb_set":
		base = "json_set"
	case "jsonb_insert":
		base = "json_insert"
	case "jsonb_array_insert":
		base = "json_array_insert"
	case "jsonb_replace":
		base = "json_replace"
	case "jsonb_remove":
		base = "json_remove"
	case "jsonb_patch":
		base = "json_patch"
	default:
		return Value{}, fmt.Errorf("%w: function %s", ErrUnsupported, name)
	}
	v, err := jsonMutation(base, args)
	if err != nil {
		return Value{}, err
	}
	if v.Kind == KindNull {
		return Null(), nil
	}
	tree, err := jsonDecode(strings.TrimSpace(v.Text(EncUTF8)))
	if err != nil {
		return Value{}, fmt.Errorf("%w: malformed JSON", ErrConstraint)
	}
	return Blob(encodeJSONB(tree)), nil
}

func jsonBFromText(s string) Value {
	v, err := jsonDecode(s)
	if err != nil {
		return Null()
	}
	return Blob(encodeJSONB(v))
}
