package sqlite

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

func mathArg(v Value) (float64, bool) {
	switch v.Kind {
	case KindNull:
		return 0, false
	case KindInt:
		return float64(v.Int), true
	case KindFloat:
		return v.Float, true
	case KindText:
		s := strings.TrimSpace(string(v.Bytes))
		if numericPrefixLen(s) == 0 {
			return 0, false
		}
		f, err := strconv.ParseFloat(s[:numericPrefixLen(s)], 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func mathResult(f float64) (Value, error) {
	if math.IsNaN(f) {
		return Null(), nil
	}
	return Float(f), nil
}

func mathFunction(name string, args []Value) (Value, bool, error) {
	arity1 := func() (float64, bool, error) {
		if len(args) != 1 {
			return 0, false, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		f, ok := mathArg(args[0])
		return f, ok, nil
	}
	switch name {
	case "acos", "asin", "atan", "cos", "sin", "tan", "cosh", "sinh", "tanh", "exp", "sqrt", "ln", "log10", "log2", "degrees", "radians":
		f, ok, err := arity1()
		if err != nil || !ok {
			return Null(), true, err
		}
		var r float64
		switch name {
		case "acos":
			if f < -1 || f > 1 {
				return Null(), true, nil
			}
			r = math.Acos(f)
		case "asin":
			if f < -1 || f > 1 {
				return Null(), true, nil
			}
			r = math.Asin(f)
		case "atan":
			r = math.Atan(f)
		case "cos":
			r = math.Cos(f)
		case "sin":
			r = math.Sin(f)
		case "tan":
			r = math.Tan(f)
		case "cosh":
			r = math.Cosh(f)
		case "sinh":
			r = math.Sinh(f)
		case "tanh":
			r = math.Tanh(f)
		case "exp":
			r = math.Exp(f)
		case "sqrt":
			if f < 0 {
				return Null(), true, nil
			}
			r = math.Sqrt(f)
		case "ln":
			if f <= 0 {
				return Null(), true, nil
			}
			r = math.Log(f)
		case "log10":
			if f <= 0 {
				return Null(), true, nil
			}
			r = math.Log10(f)
		case "log2":
			if f <= 0 {
				return Null(), true, nil
			}
			r = math.Log2(f)
		case "degrees":
			r = f * 180 / math.Pi
		case "radians":
			r = f * math.Pi / 180
		}
		v, err := mathResult(r)
		return v, true, err
	case "acosh", "asinh", "atanh":
		f, ok, err := arity1()
		if err != nil || !ok {
			return Null(), true, err
		}
		var r float64
		switch name {
		case "acosh":
			if f < 1 {
				return Null(), true, nil
			}
			r = math.Acosh(f)
		case "asinh":
			r = math.Asinh(f)
		case "atanh":
			if f < -1 || f > 1 {
				return Null(), true, nil
			}
			r = math.Atanh(f)
		}
		v, err := mathResult(r)
		return v, true, err
	case "atan2", "mod", "pow", "power":
		if len(args) != 2 {
			return Value{}, true, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		a, ok1 := mathArg(args[0])
		b, ok2 := mathArg(args[1])
		if !ok1 || !ok2 {
			return Null(), true, nil
		}
		var r float64
		switch name {
		case "atan2":
			r = math.Atan2(a, b)
		case "mod":
			if b == 0 {
				return Null(), true, nil
			}
			r = math.Mod(a, b)
		case "pow", "power":
			r = math.Pow(a, b)
		}
		v, err := mathResult(r)
		return v, true, err
	case "log":
		if len(args) != 1 && len(args) != 2 {
			return Value{}, true, fmt.Errorf("%w: log arity", ErrSyntax)
		}
		if len(args) == 1 {
			f, ok := mathArg(args[0])
			if !ok || f <= 0 {
				return Null(), true, nil
			}
			v, err := mathResult(math.Log10(f))
			return v, true, err
		}
		base, ok1 := mathArg(args[0])
		f, ok2 := mathArg(args[1])
		if !ok1 || !ok2 || base <= 0 || base == 1 || f <= 0 {
			return Null(), true, nil
		}
		v, err := mathResult(math.Log(f) / math.Log(base))
		return v, true, err
	case "pi":
		if len(args) != 0 {
			return Value{}, true, fmt.Errorf("%w: pi arity", ErrSyntax)
		}
		return Float(math.Pi), true, nil
	}
	return Value{}, false, nil
}
