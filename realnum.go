package sqlite

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

// This file renders printf's floating point conversions. The C library decodes a
// real to at most sixteen significant digits (twenty with the ! flag), rounds
// that digit string away from zero at the requested precision, and pads with
// zeros; it never prints the exact binary expansion. A precision beyond the
// digits it decoded therefore shows zeros, which is why "%.17g" of 0.1 is "0.1"
// while "%.17f" of 0.1 is "0.10000000000000000".

// printfReal rounds a real to the requested precision and renders it for the f,
// e and g conversions. sign is not included.
func printfReal(f float64, verb byte, prec int, altForm bool) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Inf"
	case math.IsInf(f, -1):
		return "-Inf"
	}
	if f < 0 {
		return "-" + printfReal(-f, verb, prec, altForm)
	}
	if verb == 'g' || verb == 'G' {
		if prec == 0 {
			prec = 1
		}
	}
	const maxDigits = 16
	var digits []byte
	var iDP int
	if f == 0 {
		digits, iDP = []byte{'0'}, 1
	} else {
		digits, iDP = realBaseDigits(new(big.Rat).SetFloat64(f), f)
	}
	iRound := prec
	switch verb {
	case 'e', 'E':
		iRound = prec + 1
	case 'f', 'F':
		iRound = iDP + prec
	}
	if iRound > maxDigits {
		iRound = maxDigits
	}
	if iRound <= 0 {
		// Fewer than one digit is kept: the value rounds to zero, or to one at
		// the weight of the last printed place.
		d := byte('0')
		if iRound == 0 && len(digits) > 0 && digits[0] >= '5' {
			d = '1'
		}
		digits, iDP = []byte{d}, iDP+1-iRound
	} else {
		digits, iDP = roundRealDigits(digits, iDP, iRound, f)
	}
	switch verb {
	case 'e', 'E':
		return printfExp(&strings.Builder{}, string(digits), iDP, prec, altForm)
	case 'f', 'F':
		return printfFixed(string(digits), iDP, prec, altForm)
	}
	// %g: significant digits, then the shorter of the fixed and exponent forms.
	exp := iDP - 1
	useExp := exp < -4 || exp >= prec
	if altForm {
		// Keep the trailing zeros the alternate form asks for.
		if n := iRound; n > len(digits) {
			digits = append(digits, []byte(strings.Repeat("0", n-len(digits)))...)
		}
		if len(digits) > prec {
			digits = digits[:prec]
		}
	}
	sig := strings.TrimRight(string(digits), "0")
	if sig == "" {
		sig = "0"
	}
	if !altForm {
		digits = []byte(sig)
	}
	if useExp {
		dec := len(digits) - 1
		if dec < 0 {
			dec = 0
		}
		return printfExp(&strings.Builder{}, string(digits), iDP, dec, altForm)
	}
	return printfFixed(string(digits), iDP, -1, altForm)
}

// printfFixed lays the digits out with the decimal point after iDP digits,
// padding the fraction to prec decimals. A negative prec asks for the natural
// length, which the %g conversion uses.
func printfFixed(digits string, iDP, prec int, altForm bool) string {
	if digits == "" {
		digits = "0"
	}
	var b strings.Builder
	if iDP <= 0 {
		b.WriteString("0")
	} else if iDP >= len(digits) {
		b.WriteString(digits)
		b.WriteString(strings.Repeat("0", iDP-len(digits)))
	} else {
		b.WriteString(digits[:iDP])
	}
	var frac string
	if iDP < 0 {
		frac = strings.Repeat("0", -iDP) + digits
	} else if iDP < len(digits) {
		frac = digits[iDP:]
	}
	if prec >= 0 {
		if len(frac) < prec {
			frac += strings.Repeat("0", prec-len(frac))
		} else {
			frac = frac[:prec]
		}
		if prec == 0 && !altForm {
			return b.String()
		}
	} else if frac == "" && !altForm {
		return b.String()
	}
	b.WriteString(".")
	b.WriteString(frac)
	return b.String()
}

// printfExp writes d.ddd e±NN with prec decimals in the mantissa.
func printfExp(b *strings.Builder, digits string, iDP, prec int, altForm bool) string {
	if digits == "" {
		digits = "0"
	}
	b.Reset()
	b.WriteByte(digits[0])
	frac := ""
	if len(digits) > 1 {
		frac = digits[1:]
	}
	if len(frac) < prec {
		frac += strings.Repeat("0", prec-len(frac))
	} else {
		frac = frac[:prec]
	}
	if prec > 0 || altForm {
		b.WriteString(".")
		b.WriteString(frac)
	}
	exp := iDP - 1
	sign := "+"
	if exp < 0 {
		sign = "-"
		exp = -exp
	}
	fmt.Fprintf(b, "e%s%02d", sign, exp)
	return b.String()
}

// printfPadZero pads with zeros after any sign, which the 0 flag asks for.
func printfPadZero(s string, width int) string {
	if width <= 0 || len(s) >= width {
		return s
	}
	pad := strings.Repeat("0", width-len(s))
	if s != "" && (s[0] == '-' || s[0] == '+' || s[0] == ' ') {
		return s[:1] + pad + s[1:]
	}
	return pad + s
}
