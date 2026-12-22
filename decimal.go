package sqlite

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

type decNum struct {
	r     *big.Rat
	scale int
}

func parseDecText(s string) (decNum, bool) {
	s = strings.TrimSpace(s)
	n := numericPrefixLen(s)
	if n == 0 {
		return decNum{r: new(big.Rat)}, true
	}
	s = s[:n]
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		if err != nil {
			return decNum{r: new(big.Rat)}, false
		}
		exp = e
		s = s[:i]
	}
	frac := 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		frac = len(s) - i - 1
		s = s[:i] + s[i+1:]
	}
	if s == "" {
		return decNum{r: new(big.Rat)}, true
	}
	var coeff big.Int
	if _, ok := coeff.SetString(s, 10); !ok {
		return decNum{r: new(big.Rat)}, false
	}
	if neg {
		coeff.Neg(&coeff)
	}
	scale := frac - exp
	if scale < 0 {
		coeff.Mul(&coeff, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-scale)), nil))
		scale = 0
	}
	r := new(big.Rat).SetInt(&coeff)
	if scale > 0 {
		r.Quo(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)))
	}
	return decNum{r: r, scale: scale}, true
}

func parseDecValue(v Value, arithmetic bool) (decNum, bool) {
	switch v.Kind {
	case KindNull:
		return decNum{}, false
	case KindInt:
		return decNum{r: new(big.Rat).SetInt64(v.Int)}, true
	case KindFloat:
		if arithmetic {
			return parseDecText(formatRealText(v.Float))
		}
		r := new(big.Rat).SetFloat64(v.Float)
		return decNum{r: r}, true
	case KindText, KindBlob:
		return parseDecText(string(v.Bytes))
	}
	return decNum{}, false
}

func formatDecScaled(r *big.Rat, scale int) string {
	return r.FloatString(scale)
}

func decExactString(r *big.Rat) string {
	if r.Sign() == 0 {
		return "0"
	}
	den := new(big.Int).Set(r.Denom())
	two, five := big.NewInt(2), big.NewInt(5)
	n2, n5 := 0, 0
	for new(big.Int).Mod(den, two).Sign() == 0 {
		den.Quo(den, two)
		n2++
	}
	for new(big.Int).Mod(den, five).Sign() == 0 {
		den.Quo(den, five)
		n5++
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		return formatDecScaled(r, 15)
	}
	scale := n2
	if n5 > scale {
		scale = n5
	}
	num := new(big.Int).Set(r.Num())
	if n2 < scale {
		num.Mul(num, new(big.Int).Exp(two, big.NewInt(int64(scale-n2)), nil))
	}
	if n5 < scale {
		num.Mul(num, new(big.Int).Exp(five, big.NewInt(int64(scale-n5)), nil))
	}
	return formatDecScaled(r, scale)
}

func decimalText(v Value) (Value, error) {
	switch v.Kind {
	case KindNull:
		return Null(), nil
	case KindInt:
		return Text(strconv.FormatInt(v.Int, 10)), nil
	case KindFloat:
		return Text(decExactString(new(big.Rat).SetFloat64(v.Float))), nil
	}
	d, _ := parseDecText(string(v.Bytes))
	return Text(formatDecScaled(d.r, d.scale)), nil
}

func scaledInteger(r *big.Rat, scale int) *big.Int {
	x := new(big.Rat).Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)))
	return new(big.Int).Quo(x.Num(), x.Denom())
}

func decimalFunction(name string, args []Value) (Value, bool, error) {
	switch name {
	case "decimal":
		if len(args) != 1 {
			return Value{}, true, fmt.Errorf("%w: decimal arity", ErrSyntax)
		}
		v, err := decimalText(args[0])
		return v, true, err
	case "decimal_add", "decimal_sub", "decimal_mul", "decimal_cmp":
		if len(args) != 2 {
			return Value{}, true, fmt.Errorf("%w: %s arity", ErrSyntax, name)
		}
		a, ok := parseDecValue(args[0], true)
		b, ok2 := parseDecValue(args[1], true)
		if !ok || !ok2 {
			return Null(), true, nil
		}
		switch name {
		case "decimal_cmp":
			return Int(int64(a.r.Cmp(b.r))), true, nil
		case "decimal_add", "decimal_sub":
			r := new(big.Rat).Set(a.r)
			if name == "decimal_add" {
				r.Add(r, b.r)
			} else {
				r.Sub(r, b.r)
			}
			scale := a.scale
			if b.scale > scale {
				scale = b.scale
			}
			return Text(formatDecScaled(r, scale)), true, nil
		case "decimal_mul":
			r := new(big.Rat).Mul(a.r, b.r)
			raw := a.scale + b.scale
			scale := raw
			if scale > 0 {
				x := scaledInteger(r, scale)
				for scale > 0 {
					q, m := new(big.Int).QuoRem(x, big.NewInt(10), new(big.Int))
					if m.Sign() != 0 {
						break
					}
					x = q
					scale--
				}
			}
			if a.scale > 0 && b.scale > 0 {
				m := a.scale
				if b.scale > m {
					m = b.scale
				}
				if scale < m {
					scale = m
				}
			}
			return Text(formatDecScaled(r, scale)), true, nil
		}
	}
	return Value{}, false, nil
}
