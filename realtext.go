package sqlite

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

// formatRealText renders a real the way SQLite's text conversion does.
func formatRealText(f float64) string { return formatRealBang(f, 'g', 17) }

// formatRealBang implements SQLite's %! flag for f, e and g conversions.
func formatRealBang(f float64, verb byte, prec int) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Inf"
	case math.IsInf(f, -1):
		return "-Inf"
	case f == 0:
		return "0.0"
	}
	neg := f < 0
	if neg {
		f = -f
	}
	if verb == 'g' && prec == 0 {
		prec = 1
	}
	r := new(big.Rat).SetFloat64(f)
	if verb == 'f' && prec != 17 {
		q := roundRatScale(r, prec)
		out := formatScaledInt(q, prec)
		if neg {
			out = "-" + out
		}
		return out
	}
	digits, iDP := realBaseDigits(r, f)
	iRound := prec
	switch verb {
	case 'e':
		iRound = prec + 1
	case 'g':

	case 'f':
		iRound = iDP + prec
		if iRound <= 0 {
			q := roundRatScale(r, prec)
			out := formatScaledInt(q, prec)
			if neg {
				out = "-" + out
			}
			return out
		}
	}
	digits, iDP = roundRealDigits(digits, iDP, iRound, f)
	var out string
	switch verb {
	case 'f':
		out = formatFixedFp(string(digits), iDP)
	case 'e':
		out = formatExpFp(string(digits), iDP)
	default:
		exp := iDP - 1
		if exp < -4 || exp > prec-1 {
			out = formatExpFp(string(digits), iDP)
		} else {
			out = formatFixedFp(string(digits), iDP)
		}
	}
	if neg {
		out = "-" + out
	}
	return out
}

func realBaseDigits(r *big.Rat, f float64) ([]byte, int) {
	if f == 0 {
		return []byte{'0'}, 1
	}
	e10 := int(math.Floor(math.Log10(f)))
	for e10 > -400 && r.Cmp(pow10Rat(e10)) < 0 {
		e10--
	}
	for e10 < 400 && r.Cmp(pow10Rat(e10+1)) >= 0 {
		e10++
	}
	z := roundRatScale(r, 17-e10)
	ten18 := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	if z.Cmp(ten18) >= 0 {
		e10++
		z.Quo(z, big.NewInt(10))
	}
	s := z.String()
	for len(s) < 18 {
		s = "0" + s
	}
	return []byte(s[:18]), e10 + 1
}

func roundRealDigits(digits []byte, iDP, iRound int, f float64) ([]byte, int) {
	if iRound == 17 && len(digits) >= 18 {
		if digits[15] == '9' && digits[14] == '9' {
			jj := 14
			for jj > 0 && digits[jj-1] == '9' {
				jj--
			}
			v := prefixInt(digits, jj)
			if jj == 0 {
				v = big.NewInt(1)
			} else {
				v.Add(v, big.NewInt(1))
			}
			if ratFloatEquals(new(big.Rat).SetFloat64(f), v, digitsExp(iDP, len(digits), jj), f) {
				iRound = jj + 1
			}
		} else if iDP >= len(digits) || (digits[15] == '0' && digits[14] == '0' && digits[13] == '0') {
			jj := 13
			for jj > 0 && digits[jj-1] == '0' {
				jj--
			}
			v := prefixInt(digits, jj)
			if ratFloatEquals(new(big.Rat).SetFloat64(f), v, digitsExp(iDP, len(digits), jj), f) {
				iRound = jj + 1
			}
		}
	}
	n := len(digits)
	if iRound > 0 && iRound < n {
		if digits[iRound] >= '5' {
			j := iRound - 1
			for {
				digits[j]++
				if digits[j] <= '9' {
					break
				}
				digits[j] = '0'
				if j == 0 {
					digits = append([]byte{'1'}, digits...)
					n++
					iDP++
					break
				}
				j--
			}
		}
		n = iRound
	}
	for n > 1 && digits[n-1] == '0' {
		n--
	}
	return digits[:n], iDP
}

func digitsExp(iDP, n, jj int) int { return (iDP - 1) - (jj - 1) }

func formatScaledInt(q *big.Int, prec int) string {
	s := q.String()
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	if prec == 0 {
		s += ".0"
	} else {
		for len(s) <= prec {
			s = "0" + s
		}
		s = s[:len(s)-prec] + "." + s[len(s)-prec:]
	}
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		if strings.HasSuffix(s, ".") {
			s += "0"
		}
	}
	if neg {
		s = "-" + s
	}
	return s
}

func formatFixedFp(digits string, iDP int) string {
	if digits == "" {
		return "0.0"
	}
	var b strings.Builder
	if iDP <= 0 {
		b.WriteString("0.")
		b.WriteString(strings.Repeat("0", -iDP))
		b.WriteString(digits)
	} else if iDP >= len(digits) {
		b.WriteString(digits)
		b.WriteString(strings.Repeat("0", iDP-len(digits)))
		b.WriteString(".0")
	} else {
		b.WriteString(digits[:iDP])
		b.WriteByte('.')
		b.WriteString(digits[iDP:])
	}
	s := b.String()
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		if strings.HasSuffix(s, ".") {
			s += "0"
		}
	}
	return s
}

func formatExpFp(digits string, iDP int) string {
	if digits == "" {
		return "0.0e+00"
	}
	var b strings.Builder
	b.WriteByte(digits[0])
	if len(digits) > 1 {
		b.WriteByte('.')
		b.WriteString(digits[1:])
	} else {
		b.WriteString(".0")
	}
	exp := iDP - 1
	sign := "+"
	if exp < 0 {
		sign = "-"
		exp = -exp
	}
	fmt.Fprintf(&b, "e%s%02d", sign, exp)
	return b.String()
}

func pow10Rat(n int) *big.Rat {
	if n >= 0 {
		return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil))
	}
	return new(big.Rat).Inv(new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-n)), nil)))
}

func roundRatScale(r *big.Rat, scale int) *big.Int {
	x := new(big.Rat).Set(r)
	x.Mul(x, pow10Rat(scale))
	num, den := x.Num(), x.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	rem.Abs(rem)
	rem.Lsh(rem, 1)
	if rem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}

func prefixInt(digits []byte, n int) *big.Int {
	v := big.NewInt(0)
	for i := 0; i < n; i++ {
		v.Mul(v, big.NewInt(10))
		v.Add(v, big.NewInt(int64(digits[i]-'0')))
	}
	return v
}

func ratFloatEquals(r *big.Rat, v *big.Int, exp int, f float64) bool {
	x := new(big.Rat).SetInt(v)
	x.Mul(x, pow10Rat(exp))
	g, _ := x.Float64()
	return g == f
}

func formatFpDigits(digits string, iDP int) string {
	if digits == "" {
		return "0.0"
	}
	e := iDP - 1
	var b strings.Builder
	if e < -4 || e > 16 {
		b.WriteByte(digits[0])
		if len(digits) > 1 {
			b.WriteByte('.')
			b.WriteString(digits[1:])
		} else {
			b.WriteString(".0")
		}
		exp := e
		sign := "+"
		if exp < 0 {
			sign = "-"
			exp = -exp
		}
		fmt.Fprintf(&b, "e%s%02d", sign, exp)
		return b.String()
	}
	if iDP <= 0 {
		b.WriteString("0.")
		b.WriteString(strings.Repeat("0", -iDP))
		b.WriteString(digits)
	} else if iDP >= len(digits) {
		b.WriteString(digits)
		b.WriteString(strings.Repeat("0", iDP-len(digits)))
		b.WriteString(".0")
	} else {
		b.WriteString(digits[:iDP])
		b.WriteByte('.')
		b.WriteString(digits[iDP:])
	}
	s := b.String()
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		if strings.HasSuffix(s, ".") {
			s += "0"
		}
	}
	return s
}
