package sqlite

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

func decimalExpFunc(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: decimal_exp arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	d, ok := parseDecValue(args[0], false)
	if !ok || d.r == nil {
		return Null(), nil
	}
	return Text(formatDecimalExp(d.r)), nil
}

func decimalPow2Func(args []Value) (Value, error) {
	if len(args) != 1 {
		return Value{}, fmt.Errorf("%w: decimal_pow2 arity", ErrSyntax)
	}
	if args[0].Kind != KindInt {
		return Null(), nil
	}
	n := args[0].Int
	if n < -4096 || n > 4096 {
		return Null(), nil
	}
	r := new(big.Rat)
	if n >= 0 {
		r.SetInt(new(big.Int).Lsh(big.NewInt(1), uint(n)))
	} else {
		r.SetFrac(big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), uint(-n)))
	}
	return Text(formatDecimalExp(r)), nil
}

func formatDecimalExp(r *big.Rat) string {
	if r == nil || r.Sign() == 0 {
		return "+0.0e+00"
	}
	sign := "+"
	if r.Sign() < 0 {
		sign = "-"
	}
	num := new(big.Int).Abs(r.Num())
	den := r.Denom()
	intPart, rem := new(big.Int), new(big.Int)
	intPart.QuoRem(num, den, rem)
	var frac strings.Builder
	for rem.Sign() != 0 && frac.Len() < 2000 {
		rem.Mul(rem, big.NewInt(10))
		d := new(big.Int).Quo(rem, den)
		rem.Mod(rem, den)
		frac.WriteByte(byte('0' + d.Int64()))
	}
	fracStr := strings.TrimRight(frac.String(), "0")
	exp := 0
	var mant string
	if intPart.Sign() != 0 {
		digits := intPart.String()
		exp = len(digits) - 1
		rest := strings.TrimRight(digits[1:]+fracStr, "0")
		mant = digits[:1]
		if rest == "" {
			mant += ".0"
		} else {
			mant += "." + rest
		}
	} else {
		idx := strings.IndexAny(fracStr, "123456789")
		if idx < 0 {
			return sign + "0.0e+00"
		}
		exp = -(idx + 1)
		rest := fracStr[idx+1:]
		mant = fracStr[idx : idx+1]
		if rest == "" {
			mant += ".0"
		} else {
			mant += "." + rest
		}
	}
	if math.IsInf(float64(exp), 0) {
		return sign + "0.0e+00"
	}
	return fmt.Sprintf("%s%se%+03d", sign, mant, exp)
}
