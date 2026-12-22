package sqlite

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

type castKind int

const (
	castNumeric castKind = iota
	castInteger
	castReal
	castText
	castBlob
)

type qcast struct {
	e   qexpr
	typ castKind
}

func (e *qcast) eval(rowid int64, vals []Value) (Value, error) {
	v, err := e.e.eval(rowid, vals)
	if err != nil {
		return Value{}, err
	}
	return castValue(v, e.typ), nil
}

func castValue(v Value, typ castKind) Value {
	if v.Kind == KindNull {
		return Null()
	}
	switch typ {
	case castInteger:
		return Int(castIntegerValue(v))
	case castReal:
		return Float(castRealValue(v))
	case castText:
		return Text(castTextValue(v))
	case castBlob:
		return Blob([]byte(castTextValue(v)))
	case castNumeric:
		if v.Kind == KindInt || v.Kind == KindFloat {
			return v
		}
		f := castRealValue(v)
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) && f >= math.MinInt64 && f < math.MaxInt64 {
			return Int(int64(f))
		}
		return Float(f)
	}
	return v
}

func castTextValue(v Value) string {
	switch v.Kind {
	case KindText, KindBlob:
		return string(v.Bytes)
	case KindInt:
		return strconv.FormatInt(v.Int, 10)
	case KindFloat:
		s := formatRealText(v.Float)
		// An infinity or NaN has no fractional part to mark.
		if !strings.ContainsAny(s, ".eE") && !math.IsInf(v.Float, 0) && !math.IsNaN(v.Float) {
			s += ".0"
		}
		return s
	}
	return ""
}

func castIntegerValue(v Value) int64 {
	switch v.Kind {
	case KindInt:
		return v.Int
	case KindFloat:
		if math.IsNaN(v.Float) {
			return 0
		}
		if v.Float >= math.MaxInt64 {
			return math.MaxInt64
		}
		if v.Float <= math.MinInt64 {
			return math.MinInt64
		}
		return int64(v.Float)
	case KindText, KindBlob:
		s := strings.TrimSpace(string(v.Bytes))
		start := 0
		if start < len(s) && (s[start] == '+' || s[start] == '-') {
			start++
		}
		end := start
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
		}
		if end == start {
			return 0
		}
		n, err := strconv.ParseInt(s[:end], 10, 64)
		if err != nil {
			if strings.HasPrefix(s, "-") {
				return math.MinInt64
			}
			return math.MaxInt64
		}
		return n
	}
	return 0
}

func castRealValue(v Value) float64 {
	switch v.Kind {
	case KindInt:
		return float64(v.Int)
	case KindFloat:
		return v.Float
	case KindText, KindBlob:
		s := strings.TrimSpace(string(v.Bytes))
		end := numericPrefixLen(s)
		if end == 0 {
			return 0
		}
		f, err := strconv.ParseFloat(s[:end], 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0
		}
		// An overflowing literal becomes an infinity, as SQLite does.
		return f
	}
	return 0
}

func numericPrefixLen(s string) int {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		ed := j
		for ed < len(s) && s[ed] >= '0' && s[ed] <= '9' {
			ed++
		}
		if ed > j {
			i = ed
		}
	}
	return i
}

func castKindForName(name string) castKind {
	n := strings.ToUpper(strings.TrimSpace(name))
	switch {
	case strings.Contains(n, "INT"):
		return castInteger
	case strings.Contains(n, "CHAR"), strings.Contains(n, "CLOB"), strings.Contains(n, "TEXT"):
		return castText
	case strings.Contains(n, "BLOB"), n == "":
		return castBlob
	case strings.Contains(n, "REAL"), strings.Contains(n, "FLOA"), strings.Contains(n, "DOUB"):
		return castReal
	}
	return castNumeric
}
