package sqlite

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func ieee754Parts(r float64) (m int64, e int) {
	neg := false
	if r < 0 {
		neg = true
		r = -r
	}
	a := math.Float64bits(r)
	if a == 0 {
		return 0, 0
	}
	if a == 0x8000000000000000 {
		return -1, -1996
	}
	e = int(a >> 52)
	m = int64(a & ((uint64(1) << 52) - 1))
	if e == 0 {
		m <<= 1
	} else {
		m |= int64(1) << 52
	}
	for e < 1075 && m > 0 && m&1 == 0 {
		m >>= 1
		e++
	}
	if neg {
		m = -m
	}
	return m, e - 1075
}

func ieee754Float(m, e int64) float64 {
	if e > 10000 {
		e = 10000
	} else if e < -10000 {
		e = -10000
	}
	neg := false
	if m < 0 {
		if m < -9223372036854775807 {
			return math.NaN()
		}
		neg = true
		m = -m
	} else if m == 0 && e > -1000 && e < 1000 {
		return 0
	}
	for (m>>32)&0xffe00000 != 0 {
		m >>= 1
		e++
	}
	for m != 0 && (m>>32)&0xfff00000 == 0 {
		m <<= 1
		e--
	}
	e += 1075
	if e <= 0 {
		if 1-e >= 64 {
			m = 0
		} else {
			m >>= 1 - e
		}
		e = 0
	} else if e > 0x7ff {
		e = 0x7ff
	}
	a := uint64(m) & ((uint64(1) << 52) - 1)
	a |= uint64(e) << 52
	if neg {
		a |= uint64(1) << 63
	}
	return math.Float64frombits(a)
}

func ieee754Function(name string, args []Value) (Value, error) {
	switch name {
	case "ieee754":
		if len(args) == 1 {
			var r float64
			if args[0].Kind == KindBlob && len(args[0].Bytes) == 8 {
				r = math.Float64frombits(binary.BigEndian.Uint64(args[0].Bytes))
			} else {
				r, _ = valueFloat(args[0])
			}
			m, e := ieee754Parts(r)
			return Text(fmt.Sprintf("ieee754(%d,%d)", m, e)), nil
		}
		if len(args) == 2 {
			m := castIntegerValue(args[0])
			e := castIntegerValue(args[1])
			return Float(ieee754Float(m, e)), nil
		}
		return Value{}, fmt.Errorf("%w: ieee754 arity", ErrSyntax)
	case "ieee754_mantissa", "ieee754_exponent":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		var r float64
		if args[0].Kind == KindBlob && len(args[0].Bytes) == 8 {
			r = math.Float64frombits(binary.BigEndian.Uint64(args[0].Bytes))
		} else {
			r, _ = valueFloat(args[0])
		}
		m, e := ieee754Parts(r)
		if name == "ieee754_mantissa" {
			return Int(m), nil
		}
		return Int(int64(e)), nil
	case "ieee754_to_blob":
		if len(args) != 1 || (args[0].Kind != KindFloat && args[0].Kind != KindInt) {
			return Null(), nil
		}
		r, _ := valueFloat(args[0])
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(r))
		return Blob(b[:]), nil
	case "ieee754_from_blob":
		if len(args) != 1 || args[0].Kind != KindBlob || len(args[0].Bytes) != 8 {
			return Null(), nil
		}
		return Float(math.Float64frombits(binary.BigEndian.Uint64(args[0].Bytes))), nil
	case "ieee754_to_int":
		if len(args) != 1 || args[0].Kind != KindFloat {
			return Null(), nil
		}
		return Int(int64(math.Float64bits(args[0].Float))), nil
	case "ieee754_from_int":
		if len(args) != 1 || args[0].Kind != KindInt {
			return Null(), nil
		}
		return Float(math.Float64frombits(uint64(args[0].Int))), nil
	case "ieee754_inc":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("%w: ieee754_inc arity", ErrSyntax)
		}
		r, _ := valueFloat(args[0])
		n := castIntegerValue(args[1])
		return Float(math.Float64frombits(math.Float64bits(r) + uint64(n))), nil
	}
	return Value{}, fmt.Errorf("%w: ieee754 function", ErrSyntax)
}

func strtodFunc(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: strtod arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	s := strings.TrimSpace(funcBytesText(args[0]))
	n := numericPrefixLen(s)
	if n == 0 {
		return Float(0), nil
	}
	f, err := strconv.ParseFloat(s[:n], 64)
	if err != nil {
		return Float(0), nil
	}
	return Float(f), nil
}
