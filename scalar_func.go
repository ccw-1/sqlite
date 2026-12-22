package sqlite

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

func evalSimpleFunc(name string, args []Value) (Value, error) {
	if v, ok, err := decimalFunction(name, args); ok {
		return v, err
	}
	if v, ok, err := mathFunction(name, args); ok {
		return v, err
	}
	switch name {
	case "__json_arrow", "__json_arrow_text", "json_array_length":
		return jsonArrowFunction(name, args)
	case "json", "jsonb", "json_valid", "json_quote", "json_type", "json_array", "json_object", "json_extract":
		return jsonFunction(name, args)
	case "jsonb_array", "jsonb_object", "jsonb_extract", "jsonb_set", "jsonb_insert", "jsonb_array_insert", "jsonb_replace", "jsonb_remove", "jsonb_patch":
		return jsonBFunction(name, args)
	case "json_pretty":
		return jsonPrettyFunction(args)
	case "json_error_position":
		return jsonErrorPositionFunction(args)
	case "json_set", "json_insert", "json_replace", "json_remove", "json_patch", "json_array_insert":
		return jsonMutation(name, args)
	case "date", "time", "datetime", "julianday", "unixepoch", "strftime", "timediff", "current_date", "current_time", "current_timestamp":
		return dateTimeFunction(name, args)
	case "likely", "unlikely":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		return args[0], nil
	case "likelihood":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: likelihood arity", ErrSyntax)
		}
		return args[0], nil
	case "glob":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: glob arity", ErrSyntax)
		}
		if args[0].Kind == KindNull || args[1].Kind == KindNull {
			return Null(), nil
		}
		return boolValue(globMatchLike(valueString(args[1]), valueString(args[0]), 0, true)), nil
	case "like":
		if len(args) < 2 || len(args) > 3 {
			return Value{}, fmt.Errorf("%w: like arity", ErrSyntax)
		}
		if args[0].Kind == KindNull || args[1].Kind == KindNull {
			return Null(), nil
		}
		esc := byte(0)
		if len(args) == 3 {
			if args[2].Kind == KindNull {
				return Null(), nil
			}
			t := valueString(args[2])
			if t != "" {
				esc = t[0]
			}
		}
		return boolValue(globMatchLike(valueString(args[1]), valueString(args[0]), esc, false)), nil
	case "stmtrand":
		return Int(int64(stmtRand())), nil
	case "sqlite_version":
		return Text("3.54.1"), nil
	case "sqlite_source_id":
		return Text("2025-01-01 00:00:00 sqlite-go"), nil
	case "fts5_source_id":
		// The fts5 module reports the build it comes from; this engine's fts5 is
		// its own, so it reports the same source id as the rest of the engine.
		if len(args) != 0 {
			return Value{}, fmt.Errorf("%w: fts5_source_id arity", ErrSyntax)
		}
		return Text("2025-01-01 00:00:00 sqlite-go"), nil
	case "rtreenode":
		return rtreenodeFunc(args)
	case "rtreedepth":
		return rtreedepthFunc(args)
	case "load_extension":
		// Extension loading is compiled out, which is what the C library reports
		// when SQLITE_OMIT_LOAD_EXTENSION is set: a clear refusal rather than an
		// unknown function.
		return Value{}, fmt.Errorf("not authorized")
	case "sqlite_compileoption_used":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: sqlite_compileoption_used arity", ErrSyntax)
		}
		return boolValue(compileOptionUsed(valueString(args[0]))), nil
	case "sqlite_compileoption_get":
		if len(args) != 1 || args[0].Kind != KindInt {
			return Null(), nil
		}
		n := args[0].Int
		if n < 0 || n >= int64(len(compileOptionList)) {
			return Null(), nil
		}
		return Text(compileOptionList[n]), nil
	case "soundex":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: soundex arity", ErrSyntax)
		}
		return Text(soundex(valueString(args[0]))), nil
	case "min", "max":
		if len(args) < 2 {
			return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		for _, v := range args {
			if v.Kind == KindNull {
				return Null(), nil
			}
		}
		best := args[0]
		for _, v := range args[1:] {
			c := compareValues(v, best)
			if name == "min" && c <= 0 || name == "max" && c > 0 {
				best = v
			}
		}
		return best, nil
	case "round":
		return roundFunc(args)
	case "sign":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		f, err := valueFloat(args[0])
		if err != nil {
			return Null(), nil
		}
		if f < 0 {
			return Int(-1), nil
		}
		if f > 0 {
			return Int(1), nil
		}
		return Int(0), nil
	case "ceil", "ceiling", "floor", "trunc":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		if args[0].Kind == KindInt {
			return args[0], nil
		}
		f, err := valueFloat(args[0])
		if err != nil {
			return Null(), nil
		}
		switch name {
		case "ceil", "ceiling":
			return Float(math.Ceil(f)), nil
		case "floor":
			return Float(math.Floor(f)), nil
		}
		return Float(math.Trunc(f)), nil
	case "octet_length":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: octet_length arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		return Int(int64(len(funcBytes(args[0])))), nil
	case "concat":
		var b strings.Builder
		for _, a := range args {
			if a.Kind != KindNull {
				b.WriteString(funcBytesText(a))
			}
		}
		return Text(b.String()), nil
	case "concat_ws":
		if len(args) == 0 || args[0].Kind == KindNull {
			return Null(), nil
		}
		sep := funcBytesText(args[0])
		var parts []string
		for _, a := range args[1:] {
			if a.Kind != KindNull {
				parts = append(parts, funcBytesText(a))
			}
		}
		return Text(strings.Join(parts, sep)), nil
	case "zeroblob":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: zeroblob arity", ErrSyntax)
		}
		n := 0
		if args[0].Kind == KindInt {
			n = int(args[0].Int)
		} else if args[0].Kind == KindFloat {
			n = int(args[0].Float)
		}
		if n < 0 {
			n = 0
		}
		return Blob(make([]byte, n)), nil
	case "randomblob":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: randomblob arity", ErrSyntax)
		}
		n := 1
		if args[0].Kind == KindInt {
			n = int(args[0].Int)
		} else if args[0].Kind == KindFloat {
			n = int(args[0].Float)
		}
		if n < 1 {
			n = 1
		}
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return Blob(b), nil
	case "random":
		if len(args) != 0 {
			return Value{}, fmt.Errorf("%w: random arity", ErrSyntax)
		}
		var b [8]byte
		_, _ = rand.Read(b[:])
		return Int(int64(binary.BigEndian.Uint64(b[:]))), nil
	case "unhex":
		return unhexFunc(args)
	case "printf", "format":
		return printfFunc(args)
	case "lower", "upper":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		s := funcBytesText(args[0])
		if name == "lower" {
			return Text(asciiFold(s)), nil
		}
		return Text(asciiUpper(s)), nil
	case "length":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		if args[0].Kind == KindBlob {
			return Int(int64(len(args[0].Bytes))), nil
		}
		return Int(int64(len([]rune(funcBytesText(args[0]))))), nil
	case "abs":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		if args[0].Kind == KindInt {
			if args[0].Int == math.MinInt64 {
				// abs() of the smallest integer has no positive counterpart, and the C
				// library raises "integer overflow" rather than wrapping.
				return Value{}, fmt.Errorf("integer overflow")
			}
			return Int(absInt(args[0].Int)), nil
		}
		f, err := valueFloat(args[0])
		if err != nil {
			return Value{}, err
		}
		return Float(math.Abs(f)), nil
	case "coalesce":
		for _, a := range args {
			if a.Kind != KindNull {
				return a, nil
			}
		}
		return Null(), nil
	case "ifnull":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: ifnull arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return args[1], nil
		}
		return args[0], nil
	case "nullif":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: nullif arity", ErrSyntax)
		}
		if args[0].Kind == KindNull || args[1].Kind == KindNull || compareValues(args[0], args[1]) == 0 {
			return Null(), nil
		}
		return args[0], nil
	case "iif", "if":
		if len(args) != 3 {
			return Value{}, fmt.Errorf("%w: iif arity", ErrSyntax)
		}
		if args[0].Kind != KindNull && truth(args[0]) {
			return args[1], nil
		}
		return args[2], nil
	case "typeof":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: typeof arity", ErrSyntax)
		}
		switch args[0].Kind {
		case KindNull:
			return Text("null"), nil
		case KindInt:
			return Text("integer"), nil
		case KindFloat:
			return Text("real"), nil
		case KindText:
			return Text("text"), nil
		case KindBlob:
			return Text("blob"), nil
		}
		return Null(), nil
	case "substr", "substring":
		return substrFunc(args)
	case "unistr":
		return unistrFunc(args)
	case "ieee754", "ieee754_mantissa", "ieee754_exponent", "ieee754_to_blob", "ieee754_from_blob", "ieee754_to_int", "ieee754_from_int", "ieee754_inc":
		return ieee754Function(name, args)
	case "decimal_exp":
		return decimalExpFunc(args)
	case "decimal_pow2":
		return decimalPow2Func(args)
	case "strtod":
		return strtodFunc(args)
	case "subtype":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: subtype arity", ErrSyntax)
		}
		return Int(0), nil
	case "sqlite_log":
		if len(args) != 2 {
			// The C library's message for the same call, which it reports when it prepares.
			return Value{}, fmt.Errorf("%w: wrong number of arguments to function sqlite_log()", ErrSyntax)
		}
		return Null(), nil
	case "sqlite_offset":
		// The real value comes from funcExpr.eval, which knows the row's table; this path is
		// reached for an argument that is not a column of a table b-tree, and the C library
		// answers NULL there (its OP_Offset sets NULL when the cursor is not a b-tree).
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: sqlite_offset arity", ErrSyntax)
		}
		return Null(), nil
	case "base64":
		return base64Func(args)
	case "base85":
		return base85Func(args)
	case "is_base85":
		return isBase85Func(args)
	case "regexp", "regexpi":
		return regexpFunc(name, args)
	case "sha1":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: sha1 arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		sum := sha1.Sum(funcBytes(args[0]))
		return Text(hex.EncodeToString(sum[:])), nil
	case "sha1b":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: sha1b arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		sum := sha1.Sum(funcBytes(args[0]))
		return Blob(sum[:]), nil
	case "sha3":
		if len(args) < 1 || len(args) > 2 {
			return Value{}, fmt.Errorf("%w: sha3 arity", ErrSyntax)
		}
		bits := 256
		if len(args) == 2 {
			if args[1].Kind != KindInt {
				return Value{}, fmt.Errorf("%w: sha3 size", ErrSyntax)
			}
			bits = int(args[1].Int)
			if bits != 224 && bits != 256 && bits != 384 && bits != 512 {
				return Value{}, fmt.Errorf("%w: sha3 size %d", ErrSyntax, bits)
			}
		}
		if args[0].Kind == KindNull {
			return Null(), nil
		}
		return Blob(sha3SumBits(funcBytes(args[0]), bits)), nil
	case "unistr_quote":
		return unistrQuoteFunc(args)
	case "instr":
		return instrFunc(args)
	case "replace":
		return replaceFunc(args)
	case "trim", "ltrim", "rtrim":
		return trimFunc(name, args)
	case "hex":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: hex arity", ErrSyntax)
		}
		if args[0].Kind == KindNull {
			return Text(""), nil
		}
		return Text(strings.ToUpper(hex.EncodeToString(funcBytes(args[0])))), nil
	case "quote":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: quote arity", ErrSyntax)
		}
		return Text(quoteValue(args[0])), nil
	case "char":
		var b strings.Builder
		for _, a := range args {
			n := 0
			if a.Kind == KindInt {
				n = int(a.Int)
			} else if a.Kind == KindFloat {
				n = int(a.Float)
			}
			if n < 0 || n > utf8.MaxRune {
				n = utf8.RuneError
			}
			b.WriteRune(rune(n))
		}
		return Text(b.String()), nil
	case "unicode":
		if len(args) != 1 || args[0].Kind == KindNull {
			return Null(), nil
		}
		text := funcBytesText(args[0])
		if text == "" {
			// There is no first character, and the C library answers NULL rather than the
			// replacement character that decoding an empty string would give.
			return Null(), nil
		}
		r, _ := utf8.DecodeRuneInString(text)
		return Int(int64(r)), nil
	}
	return Value{}, fmt.Errorf("%w: function %s", ErrUnsupported, name)
}

func funcBytesText(v Value) string {
	switch v.Kind {
	case KindText, KindBlob:
		return string(v.Bytes)
	case KindInt:
		return fmt.Sprintf("%d", v.Int)
	case KindFloat:
		return formatRealText(v.Float)
	}
	return ""
}

func asciiUpper(s string) string {
	b := []byte(s)
	upperASCIIInPlace(b)
	return string(b)
}

func absInt(v int64) int64 {
	if v < 0 {
		if v == math.MinInt64 {
			return v
		}
		return -v
	}
	return v
}

var _ = strings.ToLower

func funcBytes(v Value) []byte {
	if v.Kind == KindBlob || v.Kind == KindText {
		return v.Bytes
	}
	return []byte(funcBytesText(v))
}

func substrFunc(args []Value) (Value, error) {
	if len(args) != 2 && len(args) != 3 {
		return Value{}, fmt.Errorf("%w: substr arity", ErrSyntax)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull || (len(args) == 3 && args[2].Kind == KindNull) {
		return Null(), nil
	}
	blob := args[0].Kind == KindBlob
	var units []rune
	var bs []byte
	if blob {
		bs = args[0].Bytes
	} else {
		units = []rune(funcBytesText(args[0]))
	}
	n := len(units)
	if blob {
		n = len(bs)
	}
	// SQLite's substr arithmetic: a negative length takes characters before
	// the start, a start of zero loses one character from the length.
	p1 := int(args[1].Int)
	p2 := n
	if len(args) == 3 {
		p2 = int(args[2].Int)
	}
	if p1 < 0 {
		p1 = n + p1
		if p1 < 0 {
			p2 += p1
			if p2 < 0 {
				p2 = 0
			}
			p1 = 0
		}
	} else if p1 > 0 {
		p1--
	} else {
		p2--
	}
	if p2 < 0 {
		p2 = -p2
		p1 -= p2
		if p1 < 0 {
			p2 += p1
			if p2 < 0 {
				p2 = 0
			}
			p1 = 0
		}
	}
	if p1 > n {
		p1 = n
	}
	if p1+p2 > n {
		p2 = n - p1
	}
	if p2 < 0 {
		p2 = 0
	}
	if blob {
		return Blob(append([]byte(nil), bs[p1:p1+p2]...)), nil
	}
	return Text(string(units[p1 : p1+p2])), nil
}

func instrFunc(args []Value) (Value, error) {
	if len(args) != 2 {
		return Value{}, fmt.Errorf("%w: instr arity", ErrSyntax)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull {
		return Null(), nil
	}
	if args[0].Kind == KindBlob || args[1].Kind == KindBlob {
		a, b := funcBytes(args[0]), funcBytes(args[1])
		if len(b) == 0 {
			return Int(1), nil
		}
		for i := 0; i+len(b) <= len(a); i++ {
			if string(a[i:i+len(b)]) == string(b) {
				return Int(int64(i + 1)), nil
			}
		}
		return Int(0), nil
	}
	a, b := []rune(funcBytesText(args[0])), []rune(funcBytesText(args[1]))
	if len(b) == 0 {
		return Int(1), nil
	}
	for i := 0; i+len(b) <= len(a); i++ {
		match := true
		for j := range b {
			if a[i+j] != b[j] {
				match = false
				break
			}
		}
		if match {
			return Int(int64(i + 1)), nil
		}
	}
	return Int(0), nil
}

func replaceFunc(args []Value) (Value, error) {
	if len(args) != 3 {
		return Value{}, fmt.Errorf("%w: replace arity", ErrSyntax)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull || args[2].Kind == KindNull {
		return Null(), nil
	}
	s, old, nw := funcBytesText(args[0]), funcBytesText(args[1]), funcBytesText(args[2])
	return Text(strings.ReplaceAll(s, old, nw)), nil
}

func trimFunc(name string, args []Value) (Value, error) {
	if len(args) != 1 && len(args) != 2 {
		return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
	}
	if args[0].Kind == KindNull || (len(args) == 2 && args[1].Kind == KindNull) {
		return Null(), nil
	}
	s := funcBytesText(args[0])
	cut := " "
	if len(args) == 2 {
		cut = funcBytesText(args[1])
	}
	switch name {
	case "ltrim":
		if cut == " " {
			s = trimLeftTable(s, &notSpaceTable)
			break
		}
		s = strings.TrimLeft(s, cut)
	case "rtrim":
		if cut == " " {
			// The common cut set goes through the table scan, which uses TRTR
			// on whole blocks on z/OS.
			s = trimRightTable(s, &notSpaceTable)
			break
		}
		s = strings.TrimRight(s, cut)
	default:
		if cut == " " {
			s = trimSpace(s)
			break
		}
		s = strings.Trim(s, cut)
	}
	return Text(s), nil
}

func quoteValue(v Value) string {
	switch v.Kind {
	case KindNull:
		return "NULL"
	case KindInt:
		return strconv.FormatInt(v.Int, 10)
	case KindFloat:
		// An infinity is written as a huge literal so the text stays valid SQL,
		// which is what the C library's quote() does.
		if math.IsInf(v.Float, 1) {
			return "9.0e+999"
		}
		if math.IsInf(v.Float, -1) {
			return "-9.0e+999"
		}
		return formatRealText(v.Float)
	case KindBlob:
		return "X'" + strings.ToUpper(hex.EncodeToString(v.Bytes)) + "'"
	case KindText:
		return "'" + strings.ReplaceAll(string(v.Bytes), "'", "''") + "'"
	}
	return "NULL"
}

func roundFunc(args []Value) (Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return Value{}, fmt.Errorf("%w: round arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	if args[0].Kind == KindInt {
		return args[0], nil
	}
	f, err := valueFloat(args[0])
	if err != nil {
		return Null(), nil
	}
	digits := 0
	if len(args) == 2 {
		if args[1].Kind == KindNull {
			return Null(), nil
		}
		digits = int(valueFloatOrZero(args[1]))
		if digits < 0 {
			digits = 0
		}
		if digits > 30 {
			digits = 30
		}
	}
	scale := math.Pow10(digits)
	return Float(math.Round(f*scale) / scale), nil
}

func unhexFunc(args []Value) (Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return Value{}, fmt.Errorf("%w: unhex arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	s := funcBytesText(args[0])
	var sep string
	if len(args) == 2 && args[1].Kind != KindNull {
		sep = funcBytesText(args[1])
	}
	var digits strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		if sep != "" && strings.IndexByte(sep, c) >= 0 {
			continue
		}
		digits.WriteByte(c)
	}
	if digits.Len()%2 != 0 {
		return Null(), nil
	}
	b, err := hex.DecodeString(digits.String())
	if err != nil {
		return Null(), nil
	}
	return Blob(b), nil
}

func soundex(s string) string {
	code := func(c byte) byte {
		switch c {
		case 'B', 'F', 'P', 'V':
			return '1'
		case 'C', 'G', 'J', 'K', 'Q', 'S', 'X', 'Z':
			return '2'
		case 'D', 'T':
			return '3'
		case 'L':
			return '4'
		case 'M', 'N':
			return '5'
		case 'R':
			return '6'
		}
		return 0
	}
	var out []byte
	var prev byte
	first := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c < 'A' || c > 'Z' {
			continue
		}
		if first {
			out = append(out, c)
			first = false
			prev = code(c)
			continue
		}
		k := code(c)
		if k != 0 && k != prev {
			out = append(out, k)
			if len(out) == 4 {
				break
			}
		}
		prev = k
	}
	if len(out) == 0 {
		return "?000"
	}
	for len(out) < 4 {
		out = append(out, '0')
	}
	return string(out)
}

func unistrFunc(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: unistr arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	src := funcBytesText(args[0])
	var b strings.Builder
	for i := 0; i < len(src); {
		c := src[i]
		if c != '\\' {
			b.WriteByte(c)
			i++
			continue
		}
		i++
		if i >= len(src) {
			return Value{}, fmt.Errorf("%w: invalid Unicode escape", ErrSyntax)
		}
		digits := 4
		switch src[i] {
		case '\\':
			b.WriteByte('\\')
			i++
			continue
		case 'u':
			i++
		case 'U':
			digits = 8
			i++
		case '+':
			digits = 6
			i++
		}
		if i+digits > len(src) {
			return Value{}, fmt.Errorf("%w: invalid Unicode escape", ErrSyntax)
		}
		n, err := strconv.ParseUint(string(src[i:i+digits]), 16, 32)
		if err != nil || n > utf8.MaxRune {
			return Value{}, fmt.Errorf("%w: invalid Unicode escape", ErrSyntax)
		}
		writeRuneBytes(&b, rune(n))
		i += digits
	}
	return Text(b.String()), nil
}

func writeRuneBytes(b *strings.Builder, r rune) {
	switch {
	case r < 0x80:
		b.WriteByte(byte(r))
	case r < 0x800:
		b.WriteByte(byte(0xC0 | r>>6))
		b.WriteByte(byte(0x80 | r&0x3F))
	case r < 0x10000:
		b.WriteByte(byte(0xE0 | r>>12))
		b.WriteByte(byte(0x80 | (r>>6)&0x3F))
		b.WriteByte(byte(0x80 | r&0x3F))
	default:
		b.WriteByte(byte(0xF0 | r>>18))
		b.WriteByte(byte(0x80 | (r>>12)&0x3F))
		b.WriteByte(byte(0x80 | (r>>6)&0x3F))
		b.WriteByte(byte(0x80 | r&0x3F))
	}
}

func unistrQuoteFunc(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: unistr_quote arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Text("NULL"), nil
	}
	if args[0].Kind != KindText {
		return Text(quoteValue(args[0])), nil
	}
	src := string(args[0].Bytes)
	control := false
	for i := 0; i < len(src); i++ {
		if src[i] < 0x20 {
			control = true
			break
		}
	}
	if !control {
		return Text(quoteValue(args[0])), nil
	}
	var b strings.Builder
	b.WriteString("unistr('")
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case c == '\'':
			b.WriteString("''")
		case c == '\\':
			b.WriteString("\\\\")
		case c < 0x20:
			fmt.Fprintf(&b, "\\u%04x", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("')")
	return Text(b.String()), nil
}

func base64Func(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: base64 arity", ErrSyntax)
	}
	if args[0].Kind == KindBlob {
		return Text(base64.StdEncoding.EncodeToString(args[0].Bytes) + "\n"), nil
	}
	if args[0].Kind != KindText {
		return Value{}, fmt.Errorf("%w: base64 accepts only blob or text", ErrConstraint)
	}
	var clean []byte
	for _, c := range args[0].Bytes {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' {
			clean = append(clean, c)
		} else if c == '=' {
			break
		}
	}
	for len(clean)%4 != 0 {
		clean = append(clean, '=')
	}
	out, err := base64.StdEncoding.DecodeString(string(clean))
	if err != nil {
		out, err = base64.RawStdEncoding.DecodeString(string(clean))
	}
	if err != nil {
		return Blob(nil), nil
	}
	return Blob(out), nil
}

func isBase85Byte(c byte) bool {
	return c >= '#' && c <= '&' || c >= '*' && c <= 'z'
}

func base85Digit(c byte) int {
	if c >= '#' && c <= '&' {
		return int(c - '#')
	}
	return int(c-'*') + 4
}

func base85Numeral(v int) byte {
	if v < 4 {
		return byte(v) + '#'
	}
	return byte(v-4) + '*'
}

func base85Func(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: base85 arity", ErrSyntax)
	}
	if args[0].Kind == KindBlob {
		data := args[0].Bytes
		var b []byte
		for len(data) >= 4 {
			v := uint32(data[0])<<24 | uint32(data[1])<<16 | uint32(data[2])<<8 | uint32(data[3])
			var group [5]byte
			for i := 4; i >= 0; i-- {
				group[i] = base85Numeral(int(v % 85))
				v /= 85
			}
			b = append(b, group[:]...)
			data = data[4:]
		}
		if len(data) > 0 {
			v := uint32(data[0])
			for _, c := range data[1:] {
				v = v<<8 | uint32(c)
			}
			n := len(data) + 1
			group := make([]byte, n)
			for i := n - 1; i >= 0; i-- {
				group[i] = base85Numeral(int(v % 85))
				v /= 85
			}
			b = append(b, group...)
		}
		return Text(string(b) + "\n"), nil
	}
	if args[0].Kind != KindText {
		return Value{}, fmt.Errorf("%w: base85 accepts only blob or text", ErrConstraint)
	}
	src := args[0].Bytes
	var out []byte
	for i := 0; i < len(src); {
		if !isBase85Byte(src[i]) {
			i++
			continue
		}
		j := i
		for j < len(src) && isBase85Byte(src[j]) {
			j++
		}
		run := src[i:j]
		for len(run) > 0 {
			n := len(run)
			if n > 5 {
				n = 5
			}
			var v uint32
			for _, c := range run[:n] {
				v = v*85 + uint32(base85Digit(c))
			}
			if n == 5 {
				out = append(out, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
			} else if n > 1 {
				for k := n - 2; k >= 0; k-- {
					out = append(out, byte(v>>(8*k)))
				}
			}
			run = run[n:]
		}
		i = j
	}
	return Blob(out), nil
}

func isBase85Func(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: is_base85 arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	if args[0].Kind != KindText {
		return Value{}, fmt.Errorf("%w: is_base85 accepts only text or NULL", ErrConstraint)
	}
	for _, c := range args[0].Bytes {
		if isBase85Byte(c) || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			continue
		}
		return Int(0), nil
	}
	return Int(1), nil
}

func regexpFunc(name string, args []Value) (Value, error) {
	if len(args) != 2 {
		return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
	}
	if args[0].Kind == KindNull || args[1].Kind == KindNull {
		return Null(), nil
	}
	pattern := funcBytesText(args[0])
	if name == "regexpi" {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Value{}, fmt.Errorf("%w: %v", ErrSyntax, err)
	}
	return boolValue(re.MatchString(funcBytesText(args[1]))), nil
}

var (
	stmtRandMu   sync.Mutex
	stmtRandX    uint32
	stmtRandInit bool
)

// stmtRand returns the pseudo-random non-negative integer of the stmtrand()
// shell function. The per-statement seed and reset of the C version are not
// modelled; every call advances the sequence.
func stmtRand() int64 {
	stmtRandMu.Lock()
	if !stmtRandInit {
		var b [8]byte
		if _, err := rand.Read(b[:]); err == nil {
			stmtRandX = binary.BigEndian.Uint32(b[0:4]) | 1
		} else {
			stmtRandX = 12345
		}
		stmtRandInit = true
	}
	x := stmtRandX
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	stmtRandX = x
	stmtRandMu.Unlock()
	return int64(x & 0x7fffffff)
}
